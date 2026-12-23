package mink

import (
	"context"
	"fmt"
	"reflect"
	"slices"
)

// UpsertPatch supplies a nonempty conflict key, literal insert values and
// separate assignments on conflict. Guard, if present, only gates the update.
// The database must enforce uniqueness on Conflict as one key.
type UpsertPatch struct {
	Conflict []string
	Insert   []Assignment
	Update   []Assignment
	Guard    *Predicate
}

// ReturningUpserter inserts a row or atomically updates the conflicting row.
// It returns the persisted model or (nil, nil) for a suppressed write.
type ReturningUpserter[T any] interface {
	UpsertReturning(ctx context.Context, patch UpsertPatch) (*T, error)
}

// PrepareUpsert returns a validated copy using mapped columns and typed values.
// Adapters must also protect any configured keys not declared by pk tags.
func PrepareUpsert[T any](patch UpsertPatch) (UpsertPatch, error) {
	m, err := writeModelFor(reflect.TypeFor[T]())
	if err != nil {
		return UpsertPatch{}, err
	}
	patch.Insert, err = m.prepareAssignments(patch.Insert, nil, true)
	if err != nil {
		return UpsertPatch{}, err
	}
	patch.Conflict, err = m.conflictColumns(patch.Conflict, patch.Insert)
	if err != nil {
		return UpsertPatch{}, err
	}
	patch.Update, err = m.prepareAssignments(patch.Update, patch.Conflict, false)
	if err != nil {
		return UpsertPatch{}, err
	}
	budget := 65535 - len(patch.Update) - len(patch.Insert)
	if budget < 0 {
		return UpsertPatch{}, fmt.Errorf("%w: too many upsert parameters", ErrInvalidQuery)
	}
	if patch.Guard != nil {
		guard, err := m.preparePredicate(*patch.Guard, 0, &budget)
		if err != nil {
			return UpsertPatch{}, err
		}
		patch.Guard = &guard
	}
	return patch, nil
}

func (m *updateModel) conflictColumns(names []string, insert []Assignment) ([]string, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: a conflict key is required", ErrInvalidQuery)
	}
	available := make(map[string]bool, len(insert))
	for _, a := range insert {
		available[a.Field] = !isNilValue(a.Value)
	}
	columns := slices.Clone(names)
	for i, name := range names {
		col := m.fields[name].column
		if !available[col] {
			return nil, fmt.Errorf("%w: conflict field %q must have one non-NULL insert value", ErrInvalidQuery, name)
		}
		delete(available, col)
		columns[i] = col
	}
	return columns, nil
}
