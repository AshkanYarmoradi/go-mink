package memory

import (
	"bytes"
	"context"
	"fmt"

	"go-mink.dev/adapters"
)

var _ adapters.ConditionalEventRewriteAdapter = (*MemoryAdapter)(nil)

// RewriteEventData replaces the data and metadata of the event at (streamID,
// version) in both the stream log and the global log (events are stored by value in
// each), preserving all other fields. See adapters.EventRewriteAdapter. Errors if no
// such event exists.
func (a *MemoryAdapter) RewriteEventData(ctx context.Context, streamID string, version int64, data []byte, metadata adapters.Metadata) error {
	return a.rewriteEventData(ctx, streamID, version, nil, data, metadata)
}

// RewriteEventDataIfMatch compares the payload bytes under the same lock as
// the rewrite. A missing or changed payload returns ErrConcurrencyConflict.
func (a *MemoryAdapter) RewriteEventDataIfMatch(ctx context.Context, streamID string, version int64, expectedData, data []byte, metadata adapters.Metadata) error {
	return a.rewriteEventData(ctx, streamID, version, &expectedData, data, metadata)
}

func (a *MemoryAdapter) rewriteEventData(ctx context.Context, streamID string, version int64, expected *[]byte, data []byte, metadata adapters.Metadata) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return adapters.ErrAdapterClosed
	}
	stream := a.streams[streamID]
	index := -1
	if stream != nil {
		for i := range stream.events {
			if stream.events[i].Version == version {
				index = i
				break
			}
		}
	}
	if expected != nil && (index < 0 || !bytes.Equal(stream.events[index].Data, *expected)) {
		return adapters.ErrConcurrencyConflict
	}
	if index < 0 {
		return fmt.Errorf("mink/memory: no event at stream %q version %d to rewrite", streamID, version)
	}
	// Store private copies (one allocation per field, shared by the two internal
	// logs) so the caller's slice/map cannot keep reaching into the stored event
	// after the rewrite — the same isolation Append gives its input.
	data = copyBytes(data)
	metadata = copyMetadata(metadata)
	stream.events[index].Data = data
	stream.events[index].Metadata = metadata
	// Keep the global log consistent with the per-stream log.
	for i := range a.globalEvents {
		if a.globalEvents[i].StreamID == streamID && a.globalEvents[i].Version == version {
			a.globalEvents[i].Data = data
			a.globalEvents[i].Metadata = metadata
			break
		}
	}
	return nil
}
