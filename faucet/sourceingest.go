package faucet

import (
	"context"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
)

// IngestSourceEvent stores an event of a webhook source, whose signature the
// caller has checked, and reports whether it was new. With
// WebhookDeps.SendOnIngest it then sends the deliveries that the event queued,
// under the limits that WebhookHandler documents, counted from started, the
// time at which the request arrived. A failure of these is logged and no error
// of the call. It returns ErrUnknownSource when the source is gone.
func (s *Service) IngestSourceEvent(ctx context.Context, ev Event, started time.Time) (inserted bool, err error) {
	if ev.SourceID <= 0 {
		return false, xerrors.New("the event is of no webhook source")
	}
	stored, inserted, err := s.store.InsertEvent(ctx, ev)
	if err != nil {
		return false, xerrors.Errorf("store the event of a webhook source: %w", err)
	}
	logger := s.logger.With(slog.F("source", ev.Source), slog.F("delivery_id", ev.DeliveryID))
	logger.Debug(ctx, "webhook of a source stored", slog.F("event_id", stored.ID), slog.F("inserted", inserted))
	if inserted {
		s.sendOnIngest(ctx, started, logger, scanStored)
	}
	return inserted, nil
}
