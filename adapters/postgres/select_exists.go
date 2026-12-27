package postgres

import (
	"context"
	"fmt"

	mink "go-mink.dev"
)

// AnyExists returns whether at least one independent Exists predicate matches
// in a single SELECT, without requiring an outer row. Each probe has its own
// alias scope. The first probe supplies the database or caller-owned WithTx.
func AnyExists(ctx context.Context, probes ...Condition) (bool, error) {
	if len(probes) == 0 {
		return false, fmt.Errorf("%w: AnyExists requires at least one probe", mink.ErrInvalidQuery)
	}
	for _, probe := range probes {
		if probe.op != "EXISTS" {
			return false, fmt.Errorf("%w: AnyExists requires Exists predicates", mink.ErrInvalidQuery)
		}
	}
	from := probes[0].table
	var args parameters
	builder := conditionBuilder{from: from, bind: args.bind, budget: 65535}
	expr, err := builder.render(relationScope{}, Condition{op: "OR", children: probes}, 0)
	if err != nil {
		return false, err
	}
	if err := requireExecutor(from.exec); err != nil {
		return false, err
	}
	var found bool
	if err := from.exec.QueryRowContext(ctx, "SELECT "+expr, args...).Scan(&found); err != nil {
		return false, fmt.Errorf("mink/postgres: query existence: %w", err)
	}
	return found, nil
}
