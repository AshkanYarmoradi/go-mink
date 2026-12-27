package adapters

import "context"

// InventoryPage reads up to limit committed events strictly after a global
// position, in ascending order. An empty page proves snapshot exhaustion.
// The reader is valid only inside WithEventInventory's callback.
type InventoryPage func(after uint64, limit int) ([]StoredEvent, error)

// EventInventoryAdapter provides a complete snapshot independent of the
// subscription watermark. When protectWrites is true, the adapter must
// exclude event writers until the callback returns or reject the operation.
// The callback may perform irreversible work only after exhausting the reader.
type EventInventoryAdapter interface {
	WithEventInventory(ctx context.Context, protectWrites bool, visit func(InventoryPage) error) error
}
