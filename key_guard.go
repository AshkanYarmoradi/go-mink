package mink

import (
	"context"
	"errors"
	"fmt"

	"go-mink.dev/encryption"
)

// keyGuard pins the identity approved for each candidate through revocation.
// Historical events can use several spellings of the same provider key.
type keyGuard struct {
	resolver encryption.KeyIdentityResolver
	cache    map[string]string
	targets  map[string]string
	refs     map[string][]string
}

func newKeyGuard(ctx context.Context, cfg *FieldEncryptionConfig, candidates map[string]struct{}) (*keyGuard, error) {
	g := &keyGuard{cache: map[string]string{}, targets: map[string]string{}, refs: map[string][]string{}}
	if cfg != nil {
		g.resolver, _ = cfg.Provider().(encryption.KeyIdentityResolver)
	}
	for ref := range candidates {
		id, err := g.resolve(ctx, ref)
		if err != nil {
			return nil, err
		}
		g.targets[ref] = id
		if id != "" {
			g.refs[id] = append(g.refs[id], ref)
		}
	}
	return g, nil
}

func (g *keyGuard) resolve(ctx context.Context, ref string) (string, error) {
	if g.resolver == nil {
		return ref, nil
	}
	if id, ok := g.cache[ref]; ok {
		return id, nil
	}
	id, err := g.resolver.ResolveKeyIdentity(ctx, ref)
	if errors.Is(err, encryption.ErrKeyPermanentlyDeleted) {
		// Keep the terminal state separate from every live identity.
		// Never infer a live target from a missing ARN's suffix.
		g.cache[ref] = ""
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("mink: resolve key for shared-key guard: %w", err)
	}
	if id == "" {
		return "", errors.New("mink: empty key identity from provider")
	}
	g.cache[ref] = id
	return id, nil
}

// revoke treats confirmed destruction as an idempotent success.
func (g *keyGuard) revoke(cfg *FieldEncryptionConfig, ref string) error {
	id, ok := g.targets[ref]
	if !ok {
		return errors.New("mink: key was not checked for revocation")
	}
	if id == "" {
		return nil
	}
	return cfg.RevokeKey(id)
}

// visit checks all equivalent candidates for every encrypted event.
func (g *keyGuard) visit(ctx context.Context, batch []StoredEvent, check func(StoredEvent, string)) error {
	for _, ev := range batch {
		if !HasEncryptionEnvelope(ev.Metadata) {
			continue
		}
		id, err := g.resolve(ctx, GetEncryptionKeyID(ev.Metadata))
		if err != nil {
			return err
		}
		for _, ref := range g.refs[id] {
			check(ev, ref)
		}
	}
	return nil
}
