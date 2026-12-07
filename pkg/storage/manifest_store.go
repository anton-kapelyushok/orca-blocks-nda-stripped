package storage

import (
	"context"
	"encoding/json"
)

func (b *Backend) loadManifestFromObjectStore(ctx context.Context, key string) (Manifest, error) {
	raw, err := b.Remote.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	var wire map[string]string
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	return ManifestFromWire(wire)
}

func (b *Backend) saveManifestToObjectStore(ctx context.Context, key string, manifest Manifest) error {
	raw, err := json.MarshalIndent(ManifestToWire(manifest), "", "  ")
	if err != nil {
		return err
	}
	return b.Remote.Put(ctx, key, raw)
}
