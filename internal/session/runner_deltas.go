package session

import (
	"context"
	"strings"
	"time"

	"github.com/langazov/gocode-go/internal/event"
)

// How streamed content is paced on its way out of the turn loop.
//
// A provider sends a response as thousands of small deltas. Each one used to
// be published as it arrived, and publishing ran projectContentDelta: a write
// transaction that reads the assistant message row, decodes its JSON, appends
// a few bytes, re-encodes the whole message and writes it back. The cost per
// delta grows with the message, so a long answer was quadratic — measured at
// 4.5 s of write-lock time for an 80 KB response — and every parallel
// subagent queued on the same write semaphore behind it.
//
// Two rates replace the one:
//
//   - deltaPublishInterval is how often accumulated text goes out as a live
//     delta event. Interfaces coalesce to a frame anyway (the TUI folds
//     events into 16 ms snapshots and re-renders markdown no more than every
//     60 ms), so this costs nothing visible and cuts the event count by the
//     same factor.
//   - deltaPersistInterval is how often that text is written to the stored
//     message. It bounds what a client that reads the timeline mid-stream is
//     missing, and what a crash loses from an unfinished part. The ended
//     event still carries, and stores, the full text.
const (
	deltaPublishInterval = 40 * time.Millisecond
	deltaPersistInterval = 500 * time.Millisecond
)

// contentStream is one kind of streamed content — text or reasoning.
type contentStream struct {
	delta      event.Definition // live event carrying coalesced text
	checkpoint event.Definition // projection-only write of the same text
	idField    string
	partID     string
	unsent     strings.Builder // arrived, not yet published
	unstored   strings.Builder // published, not yet in the stored message
}

// deltaCoalescer batches a turn's streamed deltas. It is owned by the turn
// loop's goroutine, the sole publisher for the turn, and is not safe for
// concurrent use.
type deltaCoalescer struct {
	bus                *event.Bus
	sessionID          string
	assistantMessageID string
	text               contentStream
	reasoning          contentStream
	// timer fires when the next publish is due; nil while nothing is
	// waiting. C exposes its channel for the turn loop's select, and is nil
	// (blocking forever) when there is no timer.
	timer         *time.Timer
	C             <-chan time.Time
	lastPublished time.Time
	lastPersisted time.Time
}

func newDeltaCoalescer(bus *event.Bus, sessionID string) *deltaCoalescer {
	return &deltaCoalescer{
		bus:       bus,
		sessionID: sessionID,
		text:      contentStream{delta: TextDelta, checkpoint: textCheckpoint, idField: "textID"},
		reasoning: contentStream{delta: ReasoningDelta, checkpoint: reasoningCheckpoint, idField: "reasoningID"},
		// A stream's first delta is published at once — it is the user's
		// time to first token — and so is any delta after a pause.
		lastPersisted: time.Now(),
	}
}

// add queues one delta. It publishes immediately when the stream has been
// quiet for a publish interval and otherwise arms the timer, so a trickle
// goes out as it arrives and a flood is batched.
func (d *deltaCoalescer) add(ctx context.Context, stream *contentStream, assistantMessageID, partID, delta string) error {
	d.assistantMessageID = assistantMessageID
	stream.partID = partID
	stream.unsent.WriteString(delta)
	wait := deltaPublishInterval - time.Since(d.lastPublished)
	if wait <= 0 {
		return d.publish(ctx)
	}
	if d.timer == nil {
		d.timer = time.NewTimer(wait)
		d.C = d.timer.C
	}
	return nil
}

// publish sends what has accumulated as live events and, when a persist
// interval has passed, writes it to the stored message. The turn loop calls
// it when C fires.
func (d *deltaCoalescer) publish(ctx context.Context) error {
	d.stopTimer()
	d.lastPublished = time.Now()
	// Reasoning first: when both are pending the model thought before it
	// spoke. They are separate parts, so the order is cosmetic.
	for _, stream := range []*contentStream{&d.reasoning, &d.text} {
		if stream.unsent.Len() == 0 {
			continue
		}
		delta := stream.unsent.String()
		stream.unsent.Reset()
		stream.unstored.WriteString(delta)
		if _, err := d.bus.Publish(ctx, stream.delta, map[string]any{
			"sessionID":          d.sessionID,
			"timestamp":          nowMillis(),
			"assistantMessageID": d.assistantMessageID,
			stream.idField:       stream.partID,
			"delta":              delta,
		}, event.PublishOptions{}); err != nil {
			return err
		}
	}
	if time.Since(d.lastPersisted) >= deltaPersistInterval {
		return d.persist(ctx)
	}
	return nil
}

// persist writes the published-but-unstored text into the assistant message.
func (d *deltaCoalescer) persist(ctx context.Context) error {
	d.lastPersisted = time.Now()
	for _, stream := range []*contentStream{&d.reasoning, &d.text} {
		if stream.unstored.Len() == 0 {
			continue
		}
		delta := stream.unstored.String()
		stream.unstored.Reset()
		if err := d.bus.Apply(ctx, stream.checkpoint, map[string]any{
			"sessionID":          d.sessionID,
			"assistantMessageID": d.assistantMessageID,
			stream.idField:       stream.partID,
			"delta":              delta,
		}); err != nil {
			return err
		}
	}
	return nil
}

// flush publishes and stores everything outstanding. The turn loop calls it
// once the stream is over, on every path: a step that fails or is abandoned
// publishes no ended event, so this is what keeps its partial text.
func (d *deltaCoalescer) flush(ctx context.Context) error {
	if err := d.publish(ctx); err != nil {
		return err
	}
	return d.persist(ctx)
}

func (d *deltaCoalescer) stopTimer() {
	if d.timer != nil {
		d.timer.Stop()
		d.timer, d.C = nil, nil
	}
}
