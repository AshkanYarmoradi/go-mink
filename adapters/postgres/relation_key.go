package postgres

import (
	"fmt"

	mink "go-mink.dev"
)

// declaredKey requires an explicit single-column primary key. The repository
// fallback to the first field is insufficient to establish uniqueness for
// externally managed tables. Their schema must enforce the declared key.
func (r Relation) declaredKey() (string, error) {
	if r.model == nil || r.key == nil {
		return "", fmt.Errorf("%w: missing relation", mink.ErrInvalidQuery)
	}
	key, err := r.key()
	if err != nil {
		return "", err
	}
	name, idx, err := modelField(r.model, key)
	if err != nil {
		return "", err
	}
	column, _ := parseFieldTag(r.model.Field(idx))
	if !column.PrimaryKey {
		return "", fmt.Errorf("%w: %q requires an explicit primary key", mink.ErrInvalidQuery, r.alias)
	}
	return name, nil
}
