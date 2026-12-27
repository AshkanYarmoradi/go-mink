package commands

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"go-mink.dev/adapters"
	"go-mink.dev/cli/config"
	"go-mink.dev/cli/styles"
	"go-mink.dev/cli/ui"
)

// NewProjectionCommand creates the projection command
func NewProjectionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "projection",
		Short: "Manage projections",
		Long: `Manage event projections - list, rebuild, pause, and resume.

Examples:
  mink projection list              # List all projections
  mink projection status OrderView  # Show projection status
  mink projection rebuild OrderView # Rebuild a projection
  mink projection pause OrderView   # Pause projection updates
  mink projection resume OrderView  # Resume projection updates`,
		Aliases: []string{"proj"},
	}

	cmd.AddCommand(newProjectionListCommand())
	cmd.AddCommand(newProjectionStatusCommand())
	cmd.AddCommand(newProjectionRebuildCommand())
	cmd.AddCommand(newProjectionPauseCommand())
	cmd.AddCommand(newProjectionResumeCommand())

	return requireSubcommand(cmd)
}

func newProjectionListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Short:   "List all projections",
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			adapter, cfg, cleanup, err := getAdapterWithConfig(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			if cfg.Database.Driver == "memory" {
				styles.Println(styles.FormatInfo("Memory driver - projections are in-memory only"))
				return nil
			}

			projections, err := adapter.ListProjections(ctx)
			if err != nil {
				return err
			}

			if len(projections) == 0 {
				styles.Println(styles.FormatInfo("No projections registered"))
				return nil
			}

			styles.Println()
			styles.Println(styles.Title.Render(styles.IconList + " Projections"))
			styles.Println()

			table := ui.NewTable("Name", "Position", "Status", "Last Updated")
			for _, p := range projections {
				status := ui.StatusBadge(terminalSafe(p.Status))
				table.AddRow(terminalSafe(p.Name), fmt.Sprintf("%d", p.Position), status, p.UpdatedAt.Format("2006-01-02 15:04:05"))
			}

			styles.Println(table.Render())
			styles.Println()

			return nil
		},
	}
}

func newProjectionStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status <name>",
		Short: "Show detailed projection status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			projection, err := adapter.GetProjection(ctx, name)
			if err != nil {
				return err
			}

			if projection == nil {
				return fmt.Errorf("projection '%s' not found", terminalSafe(name))
			}

			totalEvents, err := adapter.GetTotalEventCount(ctx)
			if err != nil {
				return err
			}

			styles.Println()
			styles.Println(styles.Title.Render(fmt.Sprintf("%s Projection: %s", styles.IconDatabase, terminalSafe(name))))
			styles.Println()

			details := []string{
				fmt.Sprintf("Name:        %s", terminalSafe(projection.Name)),
				fmt.Sprintf("Position:    %d / %d", projection.Position, totalEvents),
				fmt.Sprintf("Status:      %s", ui.StatusBadge(terminalSafe(projection.Status))),
				fmt.Sprintf("Last Update: %s", projection.UpdatedAt.Format(time.RFC3339)),
			}

			for _, d := range details {
				styles.Println("  " + styles.Normal.Render(d))
			}

			if totalEvents > 0 {
				progress := float64(projection.Position) / float64(totalEvents) * 100
				styles.Println()
				styles.Println(styles.Subtitle.Render("  Progress:"))
				styles.Println(renderProgressBar(progress, 40))
			}

			return nil
		},
	}
}

func newProjectionRebuildCommand() *cobra.Command {
	var skipConfirm bool

	cmd := &cobra.Command{
		Use:   "rebuild <name>",
		Short: "Rebuild a projection from scratch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			// Check if projection exists
			projection, err := adapter.GetProjection(ctx, name)
			if err != nil {
				return err
			}
			if projection == nil {
				return fmt.Errorf("projection '%s' not found", terminalSafe(name))
			}

			// Confirm rebuild (skip if --yes flag)
			if !skipConfirm {
				var confirmed bool
				form := huh.NewForm(
					huh.NewGroup(
						huh.NewConfirm().
							Title(fmt.Sprintf("Rebuild projection '%s'?", terminalSafe(name))).
							Description("This will reset the checkpoint and replay all events").
							Value(&confirmed),
					),
				).WithTheme(huh.ThemeFunc(huh.ThemeDracula))

				if err := form.Run(); err != nil {
					return err
				}

				if !confirmed {
					styles.Println(styles.FormatInfo("Cancelled"))
					return nil
				}
			}

			styles.Println()
			styles.Printf("%s Rebuilding projection '%s'...\n\n", styles.IconPending, terminalSafe(name))

			// Reset checkpoint to 0
			if err := adapter.ResetProjectionCheckpoint(ctx, name); err != nil {
				return fmt.Errorf("failed to reset checkpoint: %w", err)
			}

			styles.Println(styles.FormatSuccess("Checkpoint reset to 0"))
			styles.Println(styles.FormatInfo("Projection will rebuild on next run"))

			return nil
		},
	}

	cmd.Flags().BoolVarP(&skipConfirm, "yes", "y", false, "Skip confirmation prompt")

	return cmd
}

// setProjectionStatusCommand creates a command that sets projection status.
func setProjectionStatusCommand(use, short, status, successVerb string) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <name>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			if err := adapter.SetProjectionStatus(ctx, name, status); err != nil {
				return err
			}

			styles.Println(styles.FormatSuccess(fmt.Sprintf("%s projection '%s'", successVerb, terminalSafe(name))))
			return nil
		},
	}
}

func newProjectionPauseCommand() *cobra.Command {
	return setProjectionStatusCommand("pause", "Pause a projection", "paused", "Paused")
}

func newProjectionResumeCommand() *cobra.Command {
	return setProjectionStatusCommand("resume", "Resume a paused projection", "active", "Resumed")
}

// NewStreamCommand creates the stream command
func NewStreamCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stream",
		Short: "Inspect and manage event streams",
		Long: `Inspect event streams, view events, and manage stream data.

Examples:
  mink stream list                    # List all streams
  mink stream events order-123        # Show events for a stream
  mink stream types order-123         # List distinct event types in a stream
  mink stream export order-123        # Export stream to JSON
  mink stream stats                   # Show event store statistics`,
	}

	cmd.AddCommand(newStreamListCommand())
	cmd.AddCommand(newStreamEventsCommand())
	cmd.AddCommand(newStreamTypesCommand())
	cmd.AddCommand(newStreamExportCommand())
	cmd.AddCommand(newStreamStatsCommand())

	return requireSubcommand(cmd)
}

func newStreamListCommand() *cobra.Command {
	var (
		maxStreams int
		prefix     string
	)

	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List event streams",
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			streams, err := adapter.ListStreams(ctx, prefix, maxStreams)
			if err != nil {
				return err
			}

			if len(streams) == 0 {
				styles.Println(styles.FormatInfo("No streams found"))
				return nil
			}

			styles.Println()
			styles.Println(styles.Title.Render(styles.IconStream + " Event Streams"))
			styles.Println()

			table := ui.NewTable("Stream ID", "Events", "Last Event", "Last Updated")
			for _, s := range streams {
				table.AddRow(terminalSafe(s.StreamID), fmt.Sprintf("%d", s.EventCount), terminalSafe(s.LastEventType), s.LastUpdated.Format("2006-01-02 15:04"))
			}

			styles.Println(table.Render())
			styles.Printf("\nShowing %d streams\n", len(streams))

			return nil
		},
	}

	cmd.Flags().IntVarP(&maxStreams, "max-streams", "n", 50, "Maximum streams to show")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "Filter by stream ID prefix")

	return cmd
}

func newStreamEventsCommand() *cobra.Command {
	var (
		maxEvents int
		from      int64
	)

	cmd := &cobra.Command{
		Use:   "events <stream-id>",
		Short: "Show events in a stream",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			streamID := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			events, err := adapter.GetStreamEvents(ctx, streamID, from, maxEvents)
			if err != nil {
				return err
			}

			if len(events) == 0 {
				styles.Println(styles.FormatInfo(fmt.Sprintf("No events in stream '%s'", terminalSafe(streamID))))
				return nil
			}

			styles.Println()
			styles.Println(styles.Title.Render(fmt.Sprintf("%s Stream: %s", styles.IconStream, terminalSafe(streamID))))
			styles.Println()

			for _, e := range events {
				styles.Println(styles.Subtitle.Render(fmt.Sprintf("Event #%d: %s", e.Version, terminalSafe(e.Type))))
				styles.Println(styles.Muted.Render(fmt.Sprintf("  ID: %s", terminalSafe(e.ID))))
				styles.Println(styles.Muted.Render(fmt.Sprintf("  Time: %s", e.Timestamp.Format(time.RFC3339))))
				styles.Println()

				// Pretty print JSON data
				var prettyData bytes.Buffer
				if err := json.Indent(&prettyData, bytes.TrimSpace(e.Data), "  ", "  "); err == nil {
					// Keep only the line breaks inserted by json.Indent.
					lines := strings.Split(prettyData.String(), "\n")
					for i, line := range lines {
						lines[i] = terminalSafe(line)
					}
					styles.Println(styles.Code.Render("  " + strings.Join(lines, "\n")))
				} else {
					styles.Println(styles.Code.Render("  " + terminalSafe(string(e.Data))))
				}
				styles.Println()
				styles.Println(ui.Divider(60))
				styles.Println()
			}

			return nil
		},
	}

	cmd.Flags().IntVarP(&maxEvents, "max-events", "n", 20, "Maximum events to show")
	cmd.Flags().Int64VarP(&from, "from", "f", 0, "Start from version")

	return cmd
}

func newStreamTypesCommand() *cobra.Command {
	var maxEvents int

	cmd := &cobra.Command{
		Use:   "types <stream-id>",
		Short: "List the distinct event types present in a stream",
		Long: `List the distinct event types stored in a stream, with a count of each.

The CLI does not load your application's serializer registry, so it cannot know which
types you registered — it reports what is present in storage so you can check each
against your RegisterEvents / RegisterAggregateEvents calls. An event type an aggregate
applies but was never registered is silently dropped on replay (use the library helper
EventStore.UnregisteredStreamTypes, or WithStrictReplay, to catch this in code).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			streamID := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			events, err := adapter.GetStreamEvents(ctx, streamID, 0, maxEvents)
			if err != nil {
				return err
			}
			if len(events) == 0 {
				styles.Println(styles.FormatInfo(fmt.Sprintf("No events in stream '%s'", terminalSafe(streamID))))
				return nil
			}

			counts := make(map[string]int)
			for _, e := range events {
				counts[e.Type]++
			}
			types := make([]string, 0, len(counts))
			for t := range counts {
				types = append(types, t)
			}
			sort.Strings(types)

			styles.Println()
			styles.Println(styles.Title.Render(fmt.Sprintf("%s Event types in %s", styles.IconStream, terminalSafe(streamID))))
			styles.Println()
			table := ui.NewTable("Event Type", "Count")
			for _, t := range types {
				table.AddRow(terminalSafe(t), fmt.Sprintf("%d", counts[t]))
			}
			styles.Println(table.Render())
			styles.Println(styles.Muted.Render("Check each type is registered in your app; unregistered types are silently dropped on aggregate replay."))
			return nil
		},
	}

	cmd.Flags().IntVarP(&maxEvents, "max-events", "n", 100000, "Maximum events to scan")
	return cmd
}

// Reserve ~ for encoded IDs, so a literal ID cannot collide with an encoded one.
var plainExportID = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,199}$`)

func streamExportName(id string) string {
	if plainExportID.MatchString(id) && filepath.IsLocal(id+".json") {
		return id + ".json"
	}
	return fmt.Sprintf("stream~%x.json", sha256.Sum256([]byte(id)))
}

func newStreamExportCommand() *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "export <stream-id>",
		Short: "Export stream events to JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			streamID := args[0]
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			// Paginate to exhaustion so large streams are exported fully
			// (GetStreamEvents is exclusive of fromVersion).
			const pageSize = 1000
			var events []adapters.StoredEvent
			fromVersion := int64(0)
			for {
				batch, err := adapter.GetStreamEvents(ctx, streamID, fromVersion, pageSize)
				if err != nil {
					return err
				}
				if len(batch) == 0 {
					break
				}
				events = append(events, batch...)
				fromVersion = batch[len(batch)-1].Version
				if len(batch) < pageSize {
					break
				}
			}

			// Convert to exportable format
			exportEvents := make([]StreamEvent, len(events))
			for i, e := range events {
				exportEvents[i] = StreamEvent{
					ID:        e.ID,
					StreamID:  e.StreamID,
					Version:   e.Version,
					Type:      e.Type,
					Data:      string(e.Data),
					Metadata:  formatMetadata(e.Metadata),
					Timestamp: e.Timestamp,
				}
			}

			data, err := json.MarshalIndent(exportEvents, "", "  ")
			if err != nil {
				return err
			}

			// Only an explicit output path authorizes replacing a file.
			// Both modes write owner-only files because events may contain PII.
			path := output
			if path == "" {
				path = streamExportName(streamID)
				err = config.CreateSecureFile(path, func(w io.Writer) error {
					_, err := w.Write(data)
					return err
				})
			} else {
				err = config.WriteSecureFile(path, data)
			}
			if err != nil {
				return err
			}

			styles.Println(styles.FormatSuccess(fmt.Sprintf("Exported %d events to %s", len(events), terminalSafe(path))))
			return nil
		},
	}

	cmd.Flags().StringVarP(&output, "output", "o", "", "Output file to replace (default: new local JSON file named from the stream ID)")

	return cmd
}

func formatMetadata(m adapters.Metadata) string {
	data, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func newStreamStatsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stats",
		Short: "Show event store statistics",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			adapter, cleanup, err := getAdapter(ctx)
			if err != nil {
				return err
			}
			defer cleanup()

			stats, err := adapter.GetEventStoreStats(ctx)
			if err != nil {
				return err
			}

			styles.Println()
			styles.Println(styles.Title.Render(styles.IconChart + " Event Store Statistics"))
			styles.Println()

			details := []string{
				fmt.Sprintf("Total Events:   %d", stats.TotalEvents),
				fmt.Sprintf("Total Streams:  %d", stats.TotalStreams),
				fmt.Sprintf("Event Types:    %d", stats.EventTypes),
				fmt.Sprintf("Avg per Stream: %.1f events", stats.AvgEventsPerStream),
			}

			for _, d := range details {
				styles.Println("  " + styles.Normal.Render(d))
			}

			if len(stats.TopEventTypes) > 0 {
				styles.Println()
				styles.Println(styles.Subtitle.Render("  Top Event Types:"))
				for i, t := range stats.TopEventTypes {
					styles.Printf("    %d. %s (%d)\n", i+1, terminalSafe(t.Type), t.Count)
				}
			}

			return nil
		},
	}
}

// StreamEvent represents an event in a stream (for export)
type StreamEvent struct {
	ID        string    `json:"id"`
	StreamID  string    `json:"stream_id"`
	Version   int64     `json:"version"`
	Type      string    `json:"type"`
	Data      string    `json:"data"`
	Metadata  string    `json:"metadata,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// renderProgressBar renders a simple text-based progress bar.
func renderProgressBar(percent float64, width int) string {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}

	filled := int(float64(width) * percent / 100)
	empty := width - filled

	bar := strings.Repeat("█", filled) + strings.Repeat("░", empty)
	return fmt.Sprintf("  [%s] %.1f%%", bar, percent)
}
