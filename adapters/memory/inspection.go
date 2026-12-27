package memory

import (
	"context"
	"strconv"
	"time"

	"go-mink.dev/adapters"
)

// Ensure MemoryAdapter implements CLI-related interfaces.
var (
	_ adapters.StreamQueryAdapter     = (*MemoryAdapter)(nil)
	_ adapters.ProjectionQueryAdapter = (*MemoryAdapter)(nil)
	_ adapters.MigrationAdapter       = (*MemoryAdapter)(nil)
	_ adapters.SchemaProvider         = (*MemoryAdapter)(nil)
)

// projectionInfo holds internal projection state for the memory adapter.
type projectionInfo struct {
	name      string
	position  int64
	status    string
	updatedAt time.Time
}

// ListStreams returns a list of stream summaries for CLI display.
func (a *MemoryAdapter) ListStreams(ctx context.Context, prefix string, limit int) ([]adapters.StreamSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	var summaries []adapters.StreamSummary
	for _, stream := range a.streams {
		if prefix != "" && !hasPrefix(stream.info.StreamID, prefix) {
			continue
		}

		lastEventType := ""
		if len(stream.events) > 0 {
			lastEventType = stream.events[len(stream.events)-1].Type
		}

		summaries = append(summaries, adapters.StreamSummary{
			StreamID:      stream.info.StreamID,
			EventCount:    stream.info.EventCount,
			LastEventType: lastEventType,
			LastUpdated:   stream.info.UpdatedAt,
		})
	}

	// Sort by last updated descending
	sortStreamSummaries(summaries)

	if limit > 0 && len(summaries) > limit {
		summaries = summaries[:limit]
	}

	return summaries, nil
}

// hasPrefix checks if a string has the given prefix.
func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// sortStreamSummaries sorts summaries by LastUpdated descending.
func sortStreamSummaries(summaries []adapters.StreamSummary) {
	// Simple bubble sort for small data sets (typical in memory adapter)
	for i := 0; i < len(summaries); i++ {
		for j := i + 1; j < len(summaries); j++ {
			if summaries[i].LastUpdated.Before(summaries[j].LastUpdated) {
				summaries[i], summaries[j] = summaries[j], summaries[i]
			}
		}
	}
}

// GetStreamEvents returns events from a stream with pagination for CLI display.
func (a *MemoryAdapter) GetStreamEvents(ctx context.Context, streamID string, fromVersion int64, limit int) ([]adapters.StoredEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	stream, exists := a.streams[streamID]
	if !exists {
		return nil, nil
	}

	var events []adapters.StoredEvent
	for _, event := range stream.events {
		if event.Version > fromVersion {
			events = append(events, cloneStoredEvent(event))
			if limit > 0 && len(events) >= limit {
				break
			}
		}
	}

	return events, nil
}

// GetEventStoreStats returns aggregate statistics about the event store.
func (a *MemoryAdapter) GetEventStoreStats(ctx context.Context) (*adapters.EventStoreStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	stats := &adapters.EventStoreStats{
		TotalEvents:  int64(len(a.globalEvents)),
		TotalStreams: int64(len(a.streams)),
	}

	// Count event types
	typeCount := make(map[string]int64)
	for _, event := range a.globalEvents {
		typeCount[event.Type]++
	}
	stats.EventTypes = int64(len(typeCount))

	if stats.TotalStreams > 0 {
		stats.AvgEventsPerStream = float64(stats.TotalEvents) / float64(stats.TotalStreams)
	}

	// Top event types (sorted by count)
	for eventType, count := range typeCount {
		stats.TopEventTypes = append(stats.TopEventTypes, adapters.EventTypeCount{
			Type:  eventType,
			Count: count,
		})
	}
	sortEventTypeCounts(stats.TopEventTypes)
	if len(stats.TopEventTypes) > 5 {
		stats.TopEventTypes = stats.TopEventTypes[:5]
	}

	return stats, nil
}

// sortEventTypeCounts sorts by count descending.
func sortEventTypeCounts(counts []adapters.EventTypeCount) {
	for i := 0; i < len(counts); i++ {
		for j := i + 1; j < len(counts); j++ {
			if counts[i].Count < counts[j].Count {
				counts[i], counts[j] = counts[j], counts[i]
			}
		}
	}
}

// ListProjections returns all registered projections.
func (a *MemoryAdapter) ListProjections(ctx context.Context) ([]adapters.ProjectionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	a.projectionsMu.RLock()
	defer a.projectionsMu.RUnlock()

	var projections []adapters.ProjectionInfo
	for _, p := range a.projections {
		projections = append(projections, adapters.ProjectionInfo{
			Name:      p.name,
			Position:  p.position,
			Status:    p.status,
			UpdatedAt: p.updatedAt,
		})
	}

	return projections, nil
}

// GetProjection returns information about a specific projection.
func (a *MemoryAdapter) GetProjection(ctx context.Context, name string) (*adapters.ProjectionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	a.projectionsMu.RLock()
	defer a.projectionsMu.RUnlock()

	p, exists := a.projections[name]
	if !exists {
		return nil, nil
	}

	return &adapters.ProjectionInfo{
		Name:      p.name,
		Position:  p.position,
		Status:    p.status,
		UpdatedAt: p.updatedAt,
	}, nil
}

// SetProjectionStatus updates a projection's status.
func (a *MemoryAdapter) SetProjectionStatus(ctx context.Context, name string, status string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.RLock()
	if a.closed {
		a.mu.RUnlock()
		return adapters.ErrAdapterClosed
	}
	a.mu.RUnlock()

	a.projectionsMu.Lock()
	defer a.projectionsMu.Unlock()

	p, exists := a.projections[name]
	if !exists {
		return adapters.ErrStreamNotFound
	}

	p.status = status
	p.updatedAt = time.Now()

	return nil
}

// ResetProjectionCheckpoint resets a projection's position to 0 for rebuild.
func (a *MemoryAdapter) ResetProjectionCheckpoint(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return adapters.ErrAdapterClosed
	}

	a.checkpoints[name] = 0

	a.projectionsMu.Lock()
	defer a.projectionsMu.Unlock()

	if p, exists := a.projections[name]; exists {
		p.position = 0
		p.updatedAt = time.Now()
	}

	return nil
}

// GetTotalEventCount returns the highest global position.
func (a *MemoryAdapter) GetTotalEventCount(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return 0, adapters.ErrAdapterClosed
	}

	return int64(a.globalPosition), nil
}

// ============================================================================
// DiagnosticAdapter Implementation
// ============================================================================

// GetDiagnosticInfo returns diagnostic information for the memory adapter.
func (a *MemoryAdapter) GetDiagnosticInfo(ctx context.Context) (*adapters.DiagnosticInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	return &adapters.DiagnosticInfo{
		Connected: true,
		Version:   "In-Memory Adapter v1.0",
		Message:   "Using in-memory storage (no database connection needed)",
	}, nil
}

// CheckSchema verifies the event store "schema" (always exists for memory).
func (a *MemoryAdapter) CheckSchema(ctx context.Context, tableName string) (*adapters.SchemaCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	// Count all events
	var totalEvents int64
	for _, stream := range a.streams {
		totalEvents += int64(len(stream.events))
	}

	message := "In-memory storage active"
	if totalEvents > 0 {
		message = "In-memory storage active (" + strconv.FormatInt(totalEvents, 10) + " events)"
	}

	return &adapters.SchemaCheckResult{
		TableExists: true,
		EventCount:  totalEvents,
		Message:     message,
	}, nil
}

// GetProjectionHealth returns projection health status for memory adapter.
func (a *MemoryAdapter) GetProjectionHealth(ctx context.Context) (*adapters.ProjectionHealthResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	a.projectionsMu.RLock()
	defer a.projectionsMu.RUnlock()

	result := &adapters.ProjectionHealthResult{
		TotalProjections: int64(len(a.projections)),
	}

	// Find max position
	result.MaxPosition = int64(a.globalPosition)

	// Count projections behind
	for _, p := range a.projections {
		if int64(p.position) < result.MaxPosition {
			result.ProjectionsBehind++
		}
	}

	if result.TotalProjections == 0 {
		result.Message = "No projections registered"
	} else if result.ProjectionsBehind > 0 {
		result.Message = strconv.FormatInt(result.ProjectionsBehind, 10) + "/" + strconv.FormatInt(result.TotalProjections, 10) + " projections behind"
	} else {
		result.Message = strconv.FormatInt(result.TotalProjections, 10) + " projections, all up to date"
	}

	return result, nil
}
