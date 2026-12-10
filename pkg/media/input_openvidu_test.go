// BEGIN OPENVIDU BLOCK

package media

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gst/go-gst/pkg/gst"
	"github.com/stretchr/testify/require"

	"github.com/livekit/ingress/pkg/gstutil"
	"github.com/livekit/ingress/pkg/types"
)

const testDecodePrefix = "decode-"

// decodeBinOf returns the name of the test decodebin that e sits in, or "".
func decodeBinOf(e gst.Element) string {
	if e == nil {
		return ""
	}
	var o gst.Object = e
	for depth := 0; depth < 16 && o != nil; depth++ {
		if name := o.GetName(); strings.HasPrefix(name, testDecodePrefix) {
			return name
		}
		o = o.GetParent()
	}
	return ""
}

// newTestDecodeBin builds a bin holding one identity per child name and
// returns it with a ghost of the first child's src pad, like the pad a
// decodebin exposes.
func newTestDecodeBin(t *testing.T, name string, children ...string) (gst.Bin, gst.Pad) {
	bin := gstutil.NewBin(name)
	var first gst.Element
	for _, child := range children {
		e, err := gstutil.NewElementWithName("identity", child)
		require.NoError(t, err)
		require.NoError(t, gstutil.Add(bin, e))
		if first == nil {
			first = e
		}
	}
	pad := gst.NewGhostPad("src", first.GetStaticPad("src"))
	require.True(t, bin.AddPad(pad))
	return bin, pad
}

// newTestElement adds an identity called name to bin and returns it.
func newTestElement(t *testing.T, bin gst.Bin, name string) gst.Element {
	e, err := gstutil.NewElementWithName("identity", name)
	require.NoError(t, err)
	require.NoError(t, gstutil.Add(bin, e))
	return e
}

// Two real decodebin3 in one bin, as an RTSP pull has: each pad must resolve
// the typefind and the multiqueue of its own decodebin.
func TestDecodeLookupsWithOneDecodebinPerStream(t *testing.T) {
	gst.Init()

	const audioBin, videoBin = testDecodePrefix + "audio", testDecodePrefix + "video"
	p, err := gstutil.ParseLaunch(
		"audiotestsrc num-buffers=200 ! wavenc ! queue2 ! decodebin3 name=" + audioBin +
			" videotestsrc num-buffers=200 ! jpegenc ! matroskamux ! queue2 ! decodebin3 name=" + videoBin)
	require.NoError(t, err)
	defer p.SetState(gst.StateNull)

	type exposed struct {
		decodeBin string
		pad       gst.Pad
		typefind  string
	}
	pads := make(chan exposed, 8)
	onPadAdded := func(e gst.Element, pad gst.Pad) {
		// Looked up here, as Input.onPadAdded does.
		typefind := decodeBinOf(decodeTypefind(p, pad))
		// Keep the stream flowing so that the other decodebin exposes its pad.
		if sink, err := gstutil.NewElement("fakesink"); err == nil {
			_ = gstutil.SetProperty(sink, "async", false)
			_ = gstutil.Add(p, sink)
			sink.SyncStateWithParent()
			pad.Link(sink.GetStaticPad("sink"))
		}
		pads <- exposed{decodeBin: e.GetName(), pad: pad, typefind: typefind}
	}
	p.GetByName(audioBin).Connect("pad-added", onPadAdded)
	p.GetByName(videoBin).Connect("pad-added", onPadAdded)

	p.SetState(gst.StatePlaying)

	in := &Input{bin: p}
	timeout := time.After(20 * time.Second)
	for in.audioOutput == nil || in.videoOutput == nil {
		select {
		case e := <-pads:
			require.Equal(t, e.decodeBin, e.typefind, "typefind of the pad's own decodebin")
			if e.decodeBin == audioBin {
				in.audioOutput = e.pad
			} else {
				in.videoOutput = e.pad
			}
		case <-timeout:
			t.Fatal("timed out waiting for the pads of both decodebins")
		}
	}

	require.Equal(t, audioBin, decodeBinOf(in.decodeMultiqueue(types.Audio)))
	require.Equal(t, videoBin, decodeBinOf(in.decodeMultiqueue(types.Video)))
}

// The typefind of the decodebin behind the pad wins over a bin-wide one of
// the same name.
func TestDecodeTypefindPrefersThePadsDecodebin(t *testing.T) {
	gst.Init()

	// The pad's decodebin is neither the first nor the last one added, so a
	// bin-wide lookup finds another one's typefind whatever its order.
	input := gstutil.NewBin("input")
	before, _ := newTestDecodeBin(t, testDecodePrefix+"before", "typefind")
	own, pad := newTestDecodeBin(t, testDecodePrefix+"own", "parser", "typefind")
	after, _ := newTestDecodeBin(t, testDecodePrefix+"after", "typefind")
	require.NoError(t, gstutil.AddMany(input, before, own, after))
	require.NotEqual(t, own.GetName(), decodeBinOf(input.GetByName("typefind")))

	typefind := decodeTypefind(input, pad)
	require.NotNil(t, typefind)
	require.Equal(t, "typefind", typefind.GetName())
	require.Equal(t, own.GetName(), decodeBinOf(typefind))
}

// Without a typefind behind the pad, the lookup is upstream's bin-wide one.
func TestDecodeTypefindFallsBackToTheBin(t *testing.T) {
	gst.Init()

	// The pad's parent is a bin with no typefind inside.
	input := gstutil.NewBin("input")
	own, pad := newTestDecodeBin(t, testDecodePrefix+"own", "parser")
	require.NoError(t, gstutil.Add(input, own))
	require.Nil(t, decodeTypefind(input, pad), "no typefind anywhere")

	newTestElement(t, input, "typefind")
	typefind := decodeTypefind(input, pad)
	require.NotNil(t, typefind)
	require.Equal(t, "typefind", typefind.GetName())
	require.Equal(t, "", decodeBinOf(typefind), "the bin-wide typefind")

	// The pad's parent is not a bin at all.
	plain := newTestElement(t, input, "plain")
	typefind = decodeTypefind(input, plain.GetStaticPad("src"))
	require.NotNil(t, typefind)
	require.Equal(t, "typefind", typefind.GetName())
}

// Each kind gets the multiqueue of the decodebin behind its own output pad.
func TestDecodeMultiqueueIsTheOneOfTheKindsDecodebin(t *testing.T) {
	gst.Init()

	input := gstutil.NewBin("input")
	audio, audioPad := newTestDecodeBin(t, testDecodePrefix+"audio", "parser", "multiqueue1")
	video, videoPad := newTestDecodeBin(t, testDecodePrefix+"video", "parser", "multiqueue0")
	require.NoError(t, gstutil.AddMany(input, audio, video))

	in := &Input{bin: input, audioOutput: audioPad, videoOutput: videoPad}

	mq := in.decodeMultiqueue(types.Audio)
	require.NotNil(t, mq)
	require.Equal(t, "multiqueue1", mq.GetName())

	mq = in.decodeMultiqueue(types.Video)
	require.NotNil(t, mq)
	require.Equal(t, "multiqueue0", mq.GetName())
}

// Nothing to return: the caller then keeps upstream's "multiqueue0".
func TestDecodeMultiqueueWithoutOne(t *testing.T) {
	gst.Init()

	input := gstutil.NewBin("input")
	in := &Input{bin: input}

	// No output pad yet, and a kind that never has one.
	require.Nil(t, in.decodeMultiqueue(types.Audio))
	require.Nil(t, in.decodeMultiqueue(types.Video))
	require.Nil(t, in.decodeMultiqueue(types.Unknown))

	// A decodebin without a multiqueue.
	own, pad := newTestDecodeBin(t, testDecodePrefix+"own", "parser")
	require.NoError(t, gstutil.Add(input, own))
	in.audioOutput = pad
	require.Nil(t, in.decodeMultiqueue(types.Audio))

	// A pad whose parent is not a bin.
	in.videoOutput = newTestElement(t, input, "plain").GetStaticPad("src")
	require.Nil(t, in.decodeMultiqueue(types.Video))
}

func TestFindDecodeElement(t *testing.T) {
	gst.Init()

	outer := gstutil.NewBin(testDecodePrefix + "outer")
	inner := gstutil.NewBin("inner")
	require.NoError(t, gstutil.Add(outer, inner))
	newTestElement(t, inner, "multiqueue7")

	// Found by name prefix, at any depth.
	found := findDecodeElement(outer, "multiqueue")
	require.NotNil(t, found)
	require.Equal(t, "multiqueue7", found.GetName())

	require.Nil(t, findDecodeElement(outer, "typefind"), "no element with that prefix")
	require.Nil(t, findDecodeElement(found, "multiqueue"), "not a bin")
	require.Nil(t, findDecodeElement(nil, "multiqueue"), "no element")
}

// writeH264TransportStream writes 2 s of H.264 video in an MPEG-TS, the stream
// of the SRT pull that failed, and returns its path.
func writeH264TransportStream(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "h264.ts")
	enc, err := gstutil.ParseLaunch(fmt.Sprintf(
		"videotestsrc num-buffers=60 ! video/x-raw,width=320,height=240,framerate=30/1 "+
			"! x264enc speed-preset=1 key-int-max=30 ! mpegtsmux ! filesink location=%s", path))
	require.NoError(t, err)
	require.NoError(t, gstutil.SetStateBlocking(enc, gst.StatePlaying))

	msg := enc.GetBus().TimedPopFiltered(
		gst.ClockTime(30*time.Second), gst.MessageEOS|gst.MessageError)
	require.NotNil(t, msg, "writing the fixture timed out")
	require.Equal(t, gst.MessageEOS, msg.Type(), msg.String())
	require.NoError(t, gstutil.SetStateBlocking(enc, gst.StateNull))

	return path
}

// The SRT pull of H.264 that ended now and then with "Your GStreamer
// installation is missing a plug-in" (srtIngressH264Test of openvidu-test-e2e).
// decodebin3 chooses the decoder of a stream on its multiqueue's thread, when
// the stream-start event comes out of the multiqueue, from the caps of the
// event's stream, and it gave that stream the parser's caps only afterwards, on
// the upstream thread. Whenever the multiqueue's thread ran first, it looked for
// a decoder of tsdemux's caps and found none. Which thread runs first cannot be
// chosen from here, so this checks what makes the order irrelevant: the stream
// already has the parser's caps when its stream-start event enters the
// multiqueue.
func TestStreamHasItsParsedCapsBeforeDecodebinChoosesTheDecoder(t *testing.T) {
	gst.Init()

	path := writeH264TransportStream(t)

	p, err := gstutil.ParseLaunch(fmt.Sprintf("filesrc location=%s ! queue2 ! decodebin3 name=dec", path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = gstutil.SetStateBlocking(p, gst.StateNull) })

	dec := p.GetByName("dec")
	storeParsedCapsOnStreams(dec)

	// The caps of a stream and those of the parser, as its stream-start event
	// enters the multiqueue: decodebin3 requests a sink pad of the multiqueue
	// for each stream, and links it to the source pad of its parsebin.
	type streamStart struct{ stream, parser string }
	streamStarts := make(chan streamStart, 8)
	multiqueue := findDecodeElement(dec, "multiqueue")
	require.NotNil(t, multiqueue)
	multiqueue.Connect("pad-added", func(_ gst.Element, pad gst.Pad) {
		if pad.GetDirection() != gst.PadSink {
			return
		}
		pad.AddProbe(gst.PadProbeTypeEventDownstream, func(pad gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			event := gstutil.ProbeEvent(info)
			if event == nil || event.GetType() != gst.EventStreamStart {
				return gst.PadProbeOK
			}
			var s streamStart
			if stream := event.ParseStream(); stream != nil {
				if caps := stream.GetCaps(); caps != nil {
					s.stream = caps.String()
				}
			}
			if peer := pad.GetPeer(); peer != nil {
				if caps := peer.GetCurrentCaps(); caps != nil {
					s.parser = caps.String()
				}
			}
			select {
			case streamStarts <- s:
			default:
			}
			return gst.PadProbeOK
		})
	})

	decoded := make(chan string, 8)
	dec.Connect("pad-added", func(_ gst.Element, pad gst.Pad) {
		if sink, err := gstutil.NewElement("fakesink"); err == nil {
			_ = gstutil.SetProperty(sink, "async", false)
			_ = gstutil.Add(p, sink)
			sink.SyncStateWithParent()
			pad.Link(sink.GetStaticPad("sink"))
		}
		decoded <- pad.GetName()
	})

	p.SetState(gst.StatePlaying)

	select {
	case s := <-streamStarts:
		require.Contains(t, s.parser, "video/x-h264")
		require.Contains(t, s.parser, "parsed=(boolean)true", "caps of the parser")
		require.Equal(t, s.parser, s.stream, "caps of the stream when its stream-start enters the multiqueue")
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the stream-start event of the video stream")
	}

	select {
	case name := <-decoded:
		require.True(t, strings.HasPrefix(name, "video_"), "decoded pad %q", name)
	case <-time.After(20 * time.Second):
		msg := p.GetBus().PopFiltered(gst.MessageError)
		t.Fatalf("timed out waiting for the decoded video pad (error on the bus: %v)", msg)
	}
}

// END OPENVIDU BLOCK
