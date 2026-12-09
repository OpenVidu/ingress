// BEGIN OPENVIDU BLOCK

// Tests for the OpenVidu fix to outputs that stalled the pipeline when they
// prerolled at the same time, and for the latency that the Pipeline gives the
// outputs since that fix. Entirely OpenVidu's.

package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-glib/pkg/glib/v2"
	"github.com/go-gst/go-gst/pkg/gst"
	"github.com/go-gst/go-gst/pkg/gstapp"
	"github.com/go-gst/go-gst/pkg/gstbase"
	"github.com/stretchr/testify/require"

	"github.com/livekit/ingress/pkg/gstutil"
	"github.com/livekit/ingress/pkg/stats"
	"github.com/livekit/ingress/pkg/types"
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

// liveAudioOutput adds an audio output to a live pipeline that is PLAYING, the
// way Pipeline.onParamsReady does, and returns both once a buffer has reached
// the sink of the output. The buffers of the source are 100 ms long, so it
// reports 100 ms of latency. Nothing dispatches the bus of the pipeline.
func liveAudioOutput(t *testing.T) (gst.Pipeline, *AudioOutput) {
	t.Helper()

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

	return pl, audio
}

// An output added to a live pipeline no longer takes it through PAUSED, where
// the pipeline gave its sinks their latency. The LATENCY messages that its
// elements post have to do it instead, or each sink renders as soon as it gets
// a buffer and the slower branch reaches the output synchronizer late.
func TestLatencyMessageGivesAnAddedOutputItsLatency(t *testing.T) {
	gst.Init()

	pl, audio := liveAudioOutput(t)

	state, _, _ := pl.GetState(gst.ClockTime(time.Second))
	require.Equal(t, gst.StatePlaying, state, "adding the output took the pipeline out of PLAYING")
	require.Zero(t, audio.sink.GetLatency(), "nothing has given the new sink a latency yet")

	p := &Pipeline{pipeline: pl}
	require.True(t, p.messageWatch(gst.NewMessageLatency(audio.sink)), "the watch must go on")

	require.GreaterOrEqual(t, time.Duration(audio.sink.GetLatency()), 100*time.Millisecond,
		"the sink must get the latency of the live source")
}

// Once a shutdown has been requested, the main loop must not go to the sinks
// for a LATENCY message: a pipeline that freezes on its way to NULL can hold
// the state lock of one of them, and SendEOS needs this thread to quit the
// loop then.
func TestLatencyMessageAfterAShutdownRequestIsIgnored(t *testing.T) {
	gst.Init()

	pl, audio := liveAudioOutput(t)

	p := &Pipeline{pipeline: pl}
	p.closed.Break()
	require.True(t, p.messageWatch(gst.NewMessageLatency(audio.sink)), "the watch must go on")

	require.Zero(t, audio.sink.GetLatency(), "the latency was distributed during a shutdown")
}

// pipelineWithoutRoom returns a Pipeline over pl whose sink builds the real
// outputs and never publishes their tracks: there is no room here, so the
// outputs drop every buffer. Enough for Pipeline.onOutputReady to add and link
// an output as it does in a session.
func pipelineWithoutRoom(t *testing.T, pl gst.Pipeline) *Pipeline {
	t.Helper()

	p := &Pipeline{
		Params:      newTestParams(t, utils.NewNoopStateNotifier()),
		pipeline:    pl,
		loop:        glib.NewMainLoop(glib.MainContextDefault(), false),
		pipelineErr: make(chan error, 1),
		eos:         newEOSDispatcher(),
		established: make(map[types.StreamKind]string),
	}
	p.sink = &WebRTCSink{
		params:          p.Params,
		errChan:         make(chan error),
		outputSync:      utils.NewOutputSynchronizer(),
		statsGatherer:   stats.NewLocalMediaStatsGatherer(),
		eos:             p.eos,
		tooSlowThrottle: core.NewThrottle(5 * time.Second),
	}
	// Ends the goroutine of AddTrack that waits for the room.
	t.Cleanup(func() { p.sink.closed.Break() })

	return p
}

// pipelineSinks returns every sink of pl, at any depth.
func pipelineSinks(pl gst.Pipeline) []gstbase.BaseSink {
	var sinks []gstbase.BaseSink
	for v := range pl.IterateRecurse().Values() {
		if sink, ok := v.(gstbase.BaseSink); ok {
			sinks = append(sinks, sink)
		}
	}
	return sinks
}

// The link probe of Pipeline.onParamsReady gives a new output the latency of
// the pipeline before its first buffer. Nothing dispatches the bus here, so no
// LATENCY message can do it in its place: without the probe the sink stays at
// no latency.
func TestOutputLinkedByThePipelineGetsItsLatency(t *testing.T) {
	gst.Init()

	// A live source with its default buffers of 1024 samples, so it reports
	// the same latency, 21.3 ms, before and after its first buffer (with
	// samplesperbuffer it only reports the new size once it has made one).
	const sourceLatency = 1024 * time.Second / 48000
	pl, err := gstutil.ParseLaunch(
		"audiotestsrc is-live=true ! audio/x-raw,rate=48000,channels=2 ! queue name=q")
	require.NoError(t, err)
	t.Cleanup(func() { _ = gstutil.SetStateBlocking(pl, gst.StateNull) })

	p := pipelineWithoutRoom(t, pl)

	// What Input does when decodebin exposes a pad.
	p.onOutputReady(pl.GetByName("q").GetStaticPad("src"), types.Audio)
	require.NoError(t, gstutil.SetStateBlocking(pl, gst.StatePlaying))

	var sinkLatency, pipelineLatency time.Duration
	require.Eventually(t, func() bool {
		sinks := pipelineSinks(pl)
		if len(sinks) != 1 {
			return false
		}
		query := gst.NewQueryLatency()
		if !pl.Query(query) {
			return false
		}
		_, latency, _ := query.ParseLatency()
		sinkLatency, pipelineLatency = time.Duration(sinks[0].GetLatency()), time.Duration(latency)
		return sinkLatency >= sourceLatency && sinkLatency == pipelineLatency
	}, 5*time.Second, 10*time.Millisecond,
		"the sink of the new output has %v of latency, the pipeline %v", &sinkLatency, &pipelineLatency)
}

// A shutdown that starts while a streaming thread is linking an output has to
// take the pipeline to NULL and stop the main loop.
//
// It did neither when the link probe and messageWatch asked the pipeline to
// recalculate its latency (gst_bin_recalculate_latency), which sends the
// LATENCY event through the pipeline and so takes its state lock. The shutdown
// holds that lock until every streaming thread has stopped, the streaming
// thread waited for it inside its probe, and the main loop did too on the
// LATENCY message of the new sink, so the watchdog of SendEOS could not quit
// the loop: Run never returned.
//
// The interleaving is forced here. The streaming thread is kept inside
// SyncStateWithParent, after it has read the state of the pipeline, until the
// shutdown has started; and the shutdown is kept in its first pass over the
// elements, with the pipeline's state lock taken, by an output that is already
// running and whose streaming thread is inside its sample callback, where an
// Output is while its sample queue is full.
//
// Runs in a child process: when it fails, the main loop stays blocked on the
// default main context, which the tests that run after this one need.
func TestShutdownWhileAnOutputIsLinkedReachesNull(t *testing.T) {
	if os.Getenv(eosChildEnv) != "1" {
		out, err := runChild(t, "TestShutdownWhileAnOutputIsLinkedReachesNull")
		require.NoError(t, err, "child process failed:\n%s", out)
		return
	}

	gst.Init()

	// The output that is already running ("other") and the stream whose
	// output is about to be linked (q).
	pl, err := gstutil.ParseLaunch(
		"videotestsrc is-live=true ! video/x-raw,width=320,height=240,framerate=30/1 ! appsink name=other async=false " +
			"audiotestsrc is-live=true samplesperbuffer=960 ! audio/x-raw,rate=48000,channels=2 ! queue name=q")
	require.NoError(t, err)

	var holdOther atomic.Bool
	otherHeld := make(chan struct{})
	releaseOther := make(chan struct{})
	var otherOnce sync.Once
	pl.GetByName("other").(gstapp.AppSink).SetCallbacks(&gstapp.AppSinkCallbacks{
		NewSample: func(sink gstapp.AppSink) gst.FlowReturn {
			sink.PullSample()
			if holdOther.Load() {
				otherOnce.Do(func() { close(otherHeld) })
				<-releaseOther
			}
			return gst.FlowOK
		},
	})

	p := pipelineWithoutRoom(t, pl)

	// Called on the thread that posts the message. The sink of the new output
	// posts NULL to READY from inside bin.SyncStateWithParent() of the link
	// probe, once that call has read the state of the pipeline.
	linking := make(chan struct{})
	releaseLink := make(chan struct{})
	var linkOnce sync.Once
	pl.GetBus().SetSyncHandler(func(_ gst.Bus, msg *gst.Message) gst.BusSyncReply {
		if msg.Type() == gst.MessageStateChanged && strings.HasPrefix(gstutil.SourceName(msg), "appsink") {
			if from, to, _ := msg.ParseStateChanged(); from == gst.StateNull && to == gst.StateReady {
				linkOnce.Do(func() {
					close(linking)
					<-releaseLink
				})
			}
		}
		return gst.BusPass
	})

	// As Pipeline.Run does.
	pl.GetBus().AddWatchFull(glib.PRIORITY_DEFAULT, func(_ gst.Bus, msg *gst.Message) bool {
		return p.messageWatch(msg)
	})
	returned := startLoop(p)
	waitRunning(t, p.loop)

	// What Input does when decodebin exposes a pad.
	p.onOutputReady(pl.GetByName("q").GetStaticPad("src"), types.Audio)
	require.NoError(t, gstutil.SetStateBlocking(pl, gst.StatePlaying))
	waitFor(t, linking, "the streaming thread to link the new output")

	holdOther.Store(true)
	waitFor(t, otherHeld, "the running output to be inside its sample callback")

	p.SendEOS(context.Background())
	require.Eventually(t, func() bool {
		_, pending, _ := pl.GetState(0)
		return pending == gst.StateNull
	}, 5*time.Second, time.Millisecond,
		"the shutdown did not start: another thread holds the state lock of the pipeline")

	// The link probe goes on to the latency. A thread waiting for a lock
	// cannot be observed, so the shutdown is released after a pause: long
	// enough for the probe to be waiting for the pipeline's state lock if it
	// ever asks for it again. The pause only makes that failure certain;
	// nothing here depends on it to pass.
	close(releaseLink)
	time.Sleep(300 * time.Millisecond)
	close(releaseOther)

	require.True(t, stoppedWithin(returned, 10*time.Second),
		"the main loop is still running 10 s after SendEOS: Run would not return")
	require.Eventually(t, func() bool {
		state, _, _ := pl.GetState(0)
		return state == gst.StateNull
	}, 10*time.Second, 10*time.Millisecond, "the pipeline did not reach NULL")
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
