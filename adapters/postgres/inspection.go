package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go-mink.dev/adapters"
)

// Ensure PostgresAdapter implements CLI-related interfaces.
var (
	_ adapters.StreamQueryAdapter     = (*PostgresAdapter)(nil)
	_ adapters.ProjectionQueryAdapter = (*PostgresAdapter)(nil)
	_ adapters.MigrationAdapter       = (*PostgresAdapter)(nil)
	_ adapters.SchemaProvider         = (*PostgresAdapter)(nil)
)

// ListStreams returns a list of stream summaries for CLI display.
func (a *PostgresAdapter) ListStreams(ctx context.Context, prefix string, limit int) ([]adapters.StreamSummary, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	query := `
		SELECT 
			s.stream_id,
			s.version as event_count,
			COALESCE((SELECT event_type FROM ` + schemaQ + `.events e WHERE e.stream_id = s.stream_id ORDER BY version DESC LIMIT 1), '') as last_event_type,
			s.updated_at as last_updated
		FROM ` + schemaQ + `.streams s
	`

	args := []interface{}{}
	argNum := 1

	if prefix != "" {
		// The caller's prefix is data, not a pattern: escape the LIKE metacharacters
		// ('%', '_' and the backslash) with escapeLikePattern — the same helper and
		// clause form the read-model CONTAINS filter and the category subscriptions
		// use — so a prefix such as "Order%" only matches streams that literally
		// start with "Order%". PostgreSQL's LIKE escape character is backslash by
		// default and that default does not depend on standard_conforming_strings,
		// whereas a literal ESCAPE '\' clause is parsed differently under each
		// setting; so no ESCAPE clause is written and the escaped prefix travels
		// only inside the bind parameter.
		query += fmt.Sprintf(" WHERE s.stream_id LIKE $%d", argNum)
		args = append(args, escapeLikePattern(prefix)+"%")
	}

	query += " ORDER BY s.updated_at DESC"

	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to list streams: %w", err)
	}
	defer func() { _ = rows.Close() }()

	streams := make([]adapters.StreamSummary, 0)
	for rows.Next() {
		var s adapters.StreamSummary
		if err := rows.Scan(&s.StreamID, &s.EventCount, &s.LastEventType, &s.LastUpdated); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan stream: %w", err)
		}
		streams = append(streams, s)
	}

	return streams, rows.Err()
}

// GetStreamEvents returns events from a stream with pagination for CLI display.
func (a *PostgresAdapter) GetStreamEvents(ctx context.Context, streamID string, fromVersion int64, limit int) ([]adapters.StoredEvent, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	rows, err := a.db.QueryContext(ctx, `
		SELECT event_id, stream_id, version, event_type, data, COALESCE(metadata, '{}'), global_position, timestamp
		FROM `+schemaQ+`.events
		WHERE stream_id = $1 AND version > $2
		ORDER BY version
		LIMIT $3
	`, streamID, fromVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get stream events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return a.scanEvents(rows)
}

// GetEventStoreStats returns aggregate statistics about the event store.
func (a *PostgresAdapter) GetEventStoreStats(ctx context.Context) (*adapters.EventStoreStats, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	stats := &adapters.EventStoreStats{}

	// Total events
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schemaQ+".events").Scan(&stats.TotalEvents); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count events: %w", err)
	}

	// Total streams
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schemaQ+".streams").Scan(&stats.TotalStreams); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count streams: %w", err)
	}

	// Event types
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT event_type) FROM "+schemaQ+".events").Scan(&stats.EventTypes); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count event types: %w", err)
	}

	// Average events per stream
	if stats.TotalStreams > 0 {
		stats.AvgEventsPerStream = float64(stats.TotalEvents) / float64(stats.TotalStreams)
	}

	// Top event types
	rows, err := a.db.QueryContext(ctx, `
		SELECT event_type, COUNT(*) as count
		FROM `+schemaQ+`.events
		GROUP BY event_type
		ORDER BY count DESC
		LIMIT 5
	`)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to query top event types: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var t adapters.EventTypeCount
		if err := rows.Scan(&t.Type, &t.Count); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan event type count: %w", err)
		}
		stats.TopEventTypes = append(stats.TopEventTypes, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to iterate top event types: %w", err)
	}

	return stats, nil
}

// ListProjections returns all registered projections.
func (a *PostgresAdapter) ListProjections(ctx context.Context) ([]adapters.ProjectionInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	// Ensure checkpoints table has status column
	_, _ = a.db.ExecContext(ctx, `ALTER TABLE `+schemaQ+`.checkpoints ADD COLUMN IF NOT EXISTS status VARCHAR(50) DEFAULT 'active'`)

	rows, err := a.db.QueryContext(ctx, `
		SELECT projection_name, position, COALESCE(status, 'active'), updated_at 
		FROM `+schemaQ+`.checkpoints 
		ORDER BY projection_name
	`)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to list projections: %w", err)
	}
	defer func() { _ = rows.Close() }()

	projections := make([]adapters.ProjectionInfo, 0)
	for rows.Next() {
		var p adapters.ProjectionInfo
		if err := rows.Scan(&p.Name, &p.Position, &p.Status, &p.UpdatedAt); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan projection: %w", err)
		}
		projections = append(projections, p)
	}

	return projections, rows.Err()
}

// GetProjection returns information about a specific projection.
func (a *PostgresAdapter) GetProjection(ctx context.Context, name string) (*adapters.ProjectionInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var p adapters.ProjectionInfo
	err := a.db.QueryRowContext(ctx, `
		SELECT projection_name, position, COALESCE(status, 'active'), updated_at 
		FROM `+schemaQ+`.checkpoints 
		WHERE projection_name = $1
	`, name).Scan(&p.Name, &p.Position, &p.Status, &p.UpdatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get projection: %w", err)
	}

	return &p, nil
}

// SetProjectionStatus updates a projection's status.
func (a *PostgresAdapter) SetProjectionStatus(ctx context.Context, name string, status string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	result, err := a.db.ExecContext(ctx, `
		UPDATE `+schemaQ+`.checkpoints 
		SET status = $1, updated_at = NOW() 
		WHERE projection_name = $2
	`, status, name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to set projection status: %w", err)
	}

	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("mink/postgres: projection '%s' not found", name)
	}

	return nil
}

// ProjectionPaused reports the pause flag at the next worker poll. A new
// projection without a checkpoint may start normally.
func (a *PostgresAdapter) ProjectionPaused(ctx context.Context, name string) (bool, error) {
	if a.closed.Load() {
		return false, ErrAdapterClosed
	}
	var paused bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+a.schemaQ+
		`.checkpoints WHERE projection_name = $1 AND status = 'paused')`, name).Scan(&paused)
	if err != nil {
		return false, fmt.Errorf("mink/postgres: read projection pause status: %w", err)
	}
	return paused, nil
}

// ResetProjectionCheckpoint resets a projection's position to 0 for rebuild.
func (a *PostgresAdapter) ResetProjectionCheckpoint(ctx context.Context, name string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		UPDATE `+schemaQ+`.checkpoints 
		SET position = 0, updated_at = NOW() 
		WHERE projection_name = $1
	`, name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to reset checkpoint: %w", err)
	}

	return nil
}

// GetTotalEventCount returns the highest global position.
func (a *PostgresAdapter) GetTotalEventCount(ctx context.Context) (int64, error) {
	if a.closed.Load() {
		return 0, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var count int64
	err := a.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(global_position), 0) FROM "+schemaQ+".events").Scan(&count)
	return count, err
}

// ============================================================================
// DiagnosticAdapter Implementation
// ============================================================================

// GetDiagnosticInfo returns database version and connection status.
func (a *PostgresAdapter) GetDiagnosticInfo(ctx context.Context) (*adapters.DiagnosticInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	info := &adapters.DiagnosticInfo{}

	// Ping to check connection
	if err := a.db.PingContext(ctx); err != nil {
		info.Connected = false
		info.Message = err.Error()
		return info, nil
	}

	info.Connected = true

	// Get PostgreSQL version
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		info.Message = "Connected but couldn't get version"
		return info, nil
	}

	// Truncate version if too long
	if len(version) > 60 {
		version = version[:60] + "..."
	}
	info.Version = version
	info.Message = "Connected successfully"

	return info, nil
}

// CheckSchema verifies the event store schema exists.
func (a *PostgresAdapter) CheckSchema(ctx context.Context, tableName string) (*adapters.SchemaCheckResult, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	result := &adapters.SchemaCheckResult{}
	tableSchema := a.schema
	if strings.Contains(tableName, ".") {
		parts := strings.SplitN(tableName, ".", 2)
		tableSchema = strings.Trim(parts[0], `"`)
		tableName = strings.Trim(parts[1], `"`)
	}

	// Check if events table exists
	var exists bool
	err := a.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables 
			WHERE table_schema = $1 AND table_name = $2
		)
	`, tableSchema, tableName).Scan(&exists)

	if err != nil {
		return nil, fmt.Errorf("failed to check schema: %w", err)
	}

	result.TableExists = exists

	if !exists {
		result.Message = fmt.Sprintf("Table '%s' not found", tableName)
		return result, nil
	}

	var count int64
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteQualifiedTable(tableSchema, tableName))
	err = a.db.QueryRowContext(ctx, query).Scan(&count)
	if err != nil {
		result.Message = fmt.Sprintf("Table exists but couldn't count events: %v", err)
		return result, nil
	}

	result.EventCount = count
	result.Message = fmt.Sprintf("Table exists (%d events)", count)

	return result, nil
}

// GetProjectionHealth returns projection health status.
func (a *PostgresAdapter) GetProjectionHealth(ctx context.Context) (*adapters.ProjectionHealthResult, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	result := &adapters.ProjectionHealthResult{}

	// Check if checkpoints table exists
	var exists bool
	err := a.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables 
			WHERE table_schema = $1 AND table_name = 'checkpoints'
		)
	`, a.schema).Scan(&exists)

	if err != nil {
		return nil, fmt.Errorf("failed to check checkpoints table: %w", err)
	}

	if !exists {
		result.Message = "No projections registered yet"
		return result, nil
	}

	// Count total projections
	checkpointsTable := quoteQualifiedTable(a.schema, "checkpoints")
	err = a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", checkpointsTable)).Scan(&result.TotalProjections)
	if err != nil {
		return nil, fmt.Errorf("failed to count projections: %w", err)
	}

	// Get max position from events
	eventsTable := quoteQualifiedTable(a.schema, "events")
	err = a.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COALESCE(MAX(global_position), 0) FROM %s", eventsTable),
	).Scan(&result.MaxPosition)
	if err != nil {
		// If events table doesn't exist, that's ok
		result.MaxPosition = 0
	}

	// Count projections behind
	if result.MaxPosition > 0 {
		err = a.db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE position < $1", checkpointsTable),
			result.MaxPosition,
		).Scan(&result.ProjectionsBehind)
		if err != nil {
			result.ProjectionsBehind = 0
		}
	}

	if result.ProjectionsBehind > 0 {
		result.Message = fmt.Sprintf("%d/%d projections behind", result.ProjectionsBehind, result.TotalProjections)
	} else {
		result.Message = fmt.Sprintf("%d projections, all up to date", result.TotalProjections)
	}

	return result, nil
}
