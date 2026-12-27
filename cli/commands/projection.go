package commands

import (
	"fmt"

	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"go-mink.dev/adapters"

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

			adapter, cfg, cleanup, err := capabilityWithConfig[adapters.ProjectionQueryAdapter](ctx)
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

			adapter, cleanup, err := getCapability[adapters.ProjectionQueryAdapter](ctx)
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

			adapter, cleanup, err := getCapability[adapters.ProjectionQueryAdapter](ctx)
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

			adapter, cleanup, err := getCapability[adapters.ProjectionQueryAdapter](ctx)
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
