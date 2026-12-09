// BEGIN OPENVIDU BLOCK

package media

import (
	"github.com/go-gst/go-gst/pkg/gst"
	"github.com/go-gst/go-gst/pkg/gstbase"

	"github.com/livekit/protocol/logger"
)

// distributeLatency gives every sink the latency of the pipeline, as
// gst_bin_recalculate_latency does, without taking the pipeline's state lock.
//
// The output sinks are not async (see newOutput), so the pipeline no longer
// computes its latency on its own when an output is added: the link probe of
// onParamsReady and the LATENCY messages of messageWatch ask for it here.
//
// RecalculateLatency sends the LATENCY event through the pipeline, and sending
// an event to an element takes its state lock. A shutdown holds the pipeline's
// state lock for as long as it takes to reach NULL, which includes waiting for
// every streaming thread to stop. A streaming thread that asked for the
// latency from its link probe at that moment waited for that lock, the
// shutdown waited for that thread, and the main loop joined them on the
// LATENCY message of the new sink: the pipeline never reached NULL, the
// watchdog of SendEOS could not quit the loop and Run never returned.
//
// Sending the event to each sink takes the state lock of that sink only. A
// shutdown holds it just while that sink changes state, which waits for the
// thread that feeds the sink at most, and that is never the thread of a link
// probe: every output has queues before its sink.
func (p *Pipeline) distributeLatency() {
	// One at a time, so that every sink ends up with the latency of the same
	// query, the latest one.
	p.latencyLock.Lock()
	defer p.latencyLock.Unlock()

	query := gst.NewQueryLatency()
	if !p.pipeline.Query(query) {
		// Some sink cannot answer: an output added and not linked yet, whose
		// own link probe comes back here, or a pipeline that is shutting down.
		logger.Debugw("pipeline latency not available yet")
		return
	}
	_, latency, _ := query.ParseLatency()

	for v := range p.pipeline.IterateRecurse().Values() {
		if sink, ok := v.(gstbase.BaseSink); ok {
			sink.SendEvent(gst.NewEventLatency(latency))
		}
	}
}

// END OPENVIDU BLOCK
