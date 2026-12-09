// BEGIN OPENVIDU BLOCK

// Tests for the OpenVidu fix to outputs that stalled the pipeline when they
// prerolled at the same time. Entirely OpenVidu's.

package media

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-gst/go-gst/pkg/gst"
	"github.com/stretchr/testify/require"

	"github.com/livekit/ingress/pkg/gstutil"
	"github.com/livekit/ingress/pkg/stats"
	"github.com/livekit/ingress/pkg/utils"
	"github.com/livekit/protocol/livekit"
)

// writeMPEG4OpusTransportStream writes 10 s of MPEG-4 Part 2 video and Opus
// audio in an MPEG-TS, the stream of the SRT pull that stalled, and returns
// its path.
func writeMPEG4OpusTransportStream(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "mpeg4-opus.ts")
	enc, err := gstutil.ParseLaunch(fmt.Sprintf(
		"mpegtsmux name=mux ! filesink location=%s "+
			"videotestsrc num-buffers=300 ! video/x-raw,width=640,height=360,framerate=30/1 "+
			"! avenc_mpeg4 ! mpeg4videoparse ! queue ! mux. "+
			"audiotestsrc num-buffers=500 samplesperbuffer=960 ! audio/x-raw,rate=48000,channels=2 "+
			"! opusenc ! queue ! mux.", path))
	require.NoError(t, err)
	require.NoError(t, gstutil.SetStateBlocking(enc, gst.StatePlaying))

	msg := enc.GetBus().TimedPopFiltered(
		gst.ClockTime(30*time.Second), gst.MessageEOS|gst.MessageError)
	require.NotNil(t, msg, "writing the fixture timed out")
	require.Equal(t, gst.MessageEOS, msg.Type(), msg.String())
	require.NoError(t, gstutil.SetStateBlocking(enc, gst.StateNull))

	return path
}

// firstBufferAt returns a channel closed when the first buffer reaches sink,
// before the sink prerolls or renders it.
func firstBufferAt(sink gst.Element) <-chan struct{} {
	reached := make(chan struct{})
	sink.GetStaticPad("sink").AddProbe(gst.PadProbeTypeBuffer, func(gst.Pad, *gst.PadProbeInfo) gst.PadProbeReturn {
		close(reached)
		return gst.PadProbeRemove
	})
	return reached
}

// The SRT pull of MPEG-4 and Opus that published both tracks and then sent
// nothing (srtIngressMPEG4_OPUSTest of openvidu-test-e2e, on mediasoup). Its
// video caps came first, so the video output was added first; the audio one
// was added before the video sink had prerolled, and the audio track was
// published first. Built here the way Pipeline.onParamsReady adds an output: a
// blocking probe on the decodebin pad links the bin and syncs it with the
// pipeline.
func TestOutputAddedWhileAnotherPrerollsDoesNotStallThePipeline(t *testing.T) {
	gst.Init()

	path := writeMPEG4OpusTransportStream(t)

	p, err := gstutil.ParseLaunch(fmt.Sprintf("filesrc location=%s ! decodebin3 name=dec", path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gstutil.SetStateBlocking(p, gst.StateNull) })

	// Each decodebin pad waits in its probe until the test hands it its bin.
	bins := map[string]chan gst.Bin{"audio": make(chan gst.Bin, 1), "video": make(chan gst.Bin, 1)}
	linked := map[string]chan struct{}{"audio": make(chan struct{}), "video": make(chan struct{})}
	p.GetByName("dec").Connect("pad-added", func(_ gst.Element, pad gst.Pad) {
		kind, _, _ := strings.Cut(pad.GetName(), "_")
		if bins[kind] == nil {
			return
		}
		pad.AddProbe(gst.PadProbeTypeBlockDownstream, func(pad gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			bin := <-bins[kind]
			if ret := pad.Link(bin.GetStaticPad("sink")); ret != gst.PadLinkOK {
				t.Errorf("linking the %s output: %v", kind, ret)
			}
			bin.SyncStateWithParent()
			close(linked[kind])
			return gst.PadProbeRemove
		})
	})

	require.NoError(t, gstutil.SetStateBlocking(p, gst.StatePlaying))

	// Built as WebRTCSink builds them. Their queues are closed so that nothing is
	// written to a track: there is no room here.
	audio, err := NewAudioOutput(&livekit.IngressAudioEncodingOptions{
		AudioCodec: livekit.AudioCodec_OPUS,
		Bitrate:    64000,
		Channels:   2,
	}, utils.NewOutputSynchronizer().AddTrack(), func() bool { return false }, stats.NewLocalMediaStatsGatherer(), newEOSDispatcher())
	require.NoError(t, err)
	t.Cleanup(func() { _ = audio.Close() })
	audio.queue.Close()

	video, err := NewVideoOutput(livekit.VideoCodec_VP8,
		&livekit.VideoLayer{Quality: livekit.VideoQuality_HIGH, Width: 640, Height: 360, Bitrate: 1_000_000},
		utils.NewOutputSynchronizer().AddTrack(), func() bool { return false }, stats.NewLocalMediaStatsGatherer(), newEOSDispatcher())
	require.NoError(t, err)
	t.Cleanup(func() { _ = video.Close() })
	video.queue.Close()
	videoBin, err := NewVideoOutputBin(&livekit.IngressVideoEncodingOptions{FrameRate: 30}, []*Output{video.Output})
	require.NoError(t, err)

	videoReached := firstBufferAt(video.sink)

	// The video output first, then the audio one.
	require.NoError(t, gstutil.Add(p, videoBin.GetBin()))
	bins["video"] <- videoBin.GetBin()
	waitFor(t, linked["video"], "the video output to be linked")

	require.NoError(t, gstutil.Add(p, audio.bin))
	bins["audio"] <- audio.bin
	waitFor(t, linked["audio"], "the audio output to be linked")

	// The audio track is published first: its output stops dropping, and the
	// stream runs on until the video one is published.
	audio.stopDropping()
	time.Sleep(time.Second)
	video.stopDropping()

	waitFor(t, videoReached, "a video buffer at the video sink")

	state, pending, ret := p.GetState(gst.ClockTime(5 * time.Second))
	require.Equal(t, gst.StatePlaying, state, "pending %v, %v", pending, ret)
}

// An output added to a live pipeline no longer takes it through PAUSED, where
// the pipeline gave its sinks their latency. The LATENCY messages that its
// elements post have to do it instead, or each sink renders as soon as it gets
// a buffer and the slower branch reaches the output synchronizer late.
func TestLatencyMessageGivesAnAddedOutputItsLatency(t *testing.T) {
	gst.Init()

	// A live source whose buffers are 100 ms long, so it reports 100 ms of
	// latency.
	pl, err := gstutil.ParseLaunch(
		"audiotestsrc name=src is-live=true samplesperbuffer=4800 ! audio/x-raw,rate=48000,channels=2 ! queue name=q")
	require.NoError(t, err)
	t.Cleanup(func() { _ = gstutil.SetStateBlocking(pl, gst.StateNull) })

	q := pl.GetByName("q").GetStaticPad("src")
	blocked := make(chan struct{})
	var once sync.Once
	block := q.AddProbe(gst.PadProbeTypeBlockDownstream, func(gst.Pad, *gst.PadProbeInfo) gst.PadProbeReturn {
		once.Do(func() { close(blocked) })
		return gst.PadProbeOK
	})
	require.NoError(t, gstutil.SetStateBlocking(pl, gst.StatePlaying))
	waitFor(t, blocked, "the source to run")

	audio, err := NewAudioOutput(&livekit.IngressAudioEncodingOptions{
		AudioCodec: livekit.AudioCodec_OPUS,
		Bitrate:    64000,
		Channels:   2,
	}, utils.NewOutputSynchronizer().AddTrack(), func() bool { return false }, stats.NewLocalMediaStatsGatherer(), newEOSDispatcher())
	require.NoError(t, err)
	t.Cleanup(func() { _ = audio.Close() })
	audio.queue.Close()
	reached := firstBufferAt(audio.sink)

	require.NoError(t, gstutil.Add(pl, audio.bin))
	require.Equal(t, gst.PadLinkOK, q.Link(audio.bin.GetStaticPad("sink")))
	require.True(t, audio.bin.SyncStateWithParent())
	q.RemoveProbe(block)
	audio.stopDropping()
	waitFor(t, reached, "a buffer at the audio sink")

	state, _, _ := pl.GetState(gst.ClockTime(time.Second))
	require.Equal(t, gst.StatePlaying, state, "adding the output took the pipeline out of PLAYING")
	require.Zero(t, audio.sink.GetLatency(), "nothing has given the new sink a latency yet")

	p := &Pipeline{pipeline: pl}
	require.True(t, p.messageWatch(gst.NewMessageLatency(audio.sink)), "the watch must go on")

	require.GreaterOrEqual(t, time.Duration(audio.sink.GetLatency()), 100*time.Millisecond,
		"the sink must get the latency of the live source")
}

func waitFor(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// END OPENVIDU BLOCK
