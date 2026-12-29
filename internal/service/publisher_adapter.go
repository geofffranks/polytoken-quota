package service

import (
	"context"

	"github.com/geofffranks/polytoken-quota/internal/publish"
	"github.com/geofffranks/polytoken-quota/internal/state"
)

// PublisherAdapter adapts the concrete publisher to the service interface.
type PublisherAdapter struct {
	Publisher publish.Publisher
}

// ApplyUnderLock delegates while the coordinator holds the transaction lock.
func (a PublisherAdapter) ApplyUnderLock(ctx context.Context, tx publish.Transaction) (state.State, error) {
	return a.Publisher.ApplyUnderLock(ctx, tx)
}

var _ Publisher = PublisherAdapter{}
var _ Publisher = (*PublisherAdapter)(nil)
