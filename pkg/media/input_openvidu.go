// BEGIN OPENVIDU BLOCK

package media

import (
	"strings"

	"github.com/go-gst/go-gst/pkg/gst"

	"github.com/livekit/ingress/pkg/gstutil"
	"github.com/livekit/ingress/pkg/types"
)

// The RTSP path (and WHIP transcoding) builds one decodebin3 per stream. Their
// children share names ("typefind" inside each parsebin) or get process-global
// ones ("multiqueue0", "multiqueue1", ... in creation order), so a lookup by
// name from the input bin can return the element of the other stream. These
// helpers scope the lookup to the decodebin behind a given pad.

// decodeTypefind returns the typefind of the decodebin that exposed pad, or
// the bin-wide "typefind" when that decodebin has none.
func decodeTypefind(bin gst.Bin, pad gst.Pad) gst.Element {
	if tf := findDecodeElement(pad.GetParentElement(), "typefind"); tf != nil {
		return tf
	}
	return bin.GetByName("typefind")
}

// decodeMultiqueue returns the multiqueue of the decodebin that exposed the
// output pad of kind, or nil.
func (i *Input) decodeMultiqueue(kind types.StreamKind) gst.Element {
	i.lock.Lock()
	var pad gst.Pad
	switch kind {
	case types.Audio:
		pad = i.audioOutput
	case types.Video:
		pad = i.videoOutput
	}
	i.lock.Unlock()

	if pad == nil {
		return nil
	}
	return findDecodeElement(pad.GetParentElement(), "multiqueue")
}

// findDecodeElement returns the first element inside decodeBin, at any depth,
// whose name starts with prefix, or nil.
func findDecodeElement(decodeBin gst.Element, prefix string) gst.Element {
	bin, ok := decodeBin.(gst.Bin)
	if !ok {
		return nil
	}
	for v := range bin.IterateRecurse().Values() {
		if e, ok := v.(gst.Element); ok && strings.HasPrefix(e.GetName(), prefix) {
			return e
		}
	}
	return nil
}

// storeParsedCapsOnStreams works around a race of decodebin3 (GStreamer
// 1.28.7) that made a pull of H.264 in MPEG-TS fail now and then, as it started,
// with "Your GStreamer installation is missing a plug-in" (decodebin3: "No
// suitable plugins found").
//
// decodebin3 chooses the decoder of a stream on its multiqueue's thread, from
// the caps of the GstStream, and it can do so as soon as the stream-start event
// comes out of the multiqueue: it does when that event completes the stream
// collection, so always for the only stream of a pull. A demuxer that creates
// the GstStream itself (tsdemux: the MPEG-TS of an SRT, UDP or HTTP pull) gives
// it its own caps, "video/x-h264, stream-format=byte-stream" for H.264, and
// decodebin3 replaces them with the parser's on the upstream thread, when the
// caps event that follows the stream-start crosses the source pad of its
// parsebin. When the multiqueue's thread gets there first, it looks for a
// decoder whose template contains the demuxer's caps. No H.264 decoder has one
// (they all name an alignment), so decodebin3 drops the stream, and the
// pipeline fails when it was the only one.
//
// The parser's caps cross that pad once before, while decodebin3 still holds
// the pad's first buffer back, and decodebin3 ignores them there because it has
// not taken note of the pad's stream yet. Storing them on the pad's stream then
// is what decodebin3 does itself a moment later, and leaves nothing to race on.
func storeParsedCapsOnStreams(decodeBin gst.Element) {
	bin, ok := decodeBin.(gst.Bin)
	if !ok {
		return
	}
	bin.ConnectDeepElementAdded(func(_ gst.Bin, _ gst.Bin, element gst.Element) {
		if factory := element.GetFactory(); factory == nil || factory.GetName() != "parsebin" {
			return
		}
		element.Connect("pad-added", func(_ gst.Element, pad gst.Pad) {
			pad.AddProbe(gst.PadProbeTypeEventDownstream, func(pad gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
				event := gstutil.ProbeEvent(info)
				if event == nil || event.GetType() != gst.EventCaps {
					return gst.PadProbeOK
				}
				if stream := pad.GetStream(); stream != nil {
					if caps := event.ParseCaps(); caps != nil {
						stream.SetCaps(caps)
					}
				}
				return gst.PadProbeOK
			})
		})
	})
}

// END OPENVIDU BLOCK
