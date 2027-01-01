package faucet_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

func TestAnEventOfASourceStartsARunThatSendsWhatIsDue(t *testing.T) {
	t.Parallel()
	d := newSendingHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	src, err := d.store.AddSource(d.ctx, "notes", time.Now())
	require.NoError(t, err)
	ev := faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: "msg_1", Type: src.Name, Data: raw(map[string]any{"a": 1})}

	d.newRunEvent(1)
	inserted, err := d.svc.IngestSourceEvent(d.ctx, ev, time.Now())
	require.NoError(t, err)
	require.True(t, inserted)
	require.Len(t, d.rcv.requests("/hook"), 1, "the run sent what was due before the call returned")

	d.newRunEvent(2)
	inserted, err = d.svc.IngestSourceEvent(d.ctx, ev, time.Now())
	require.NoError(t, err)
	require.False(t, inserted)
	require.Len(t, d.rcv.requests("/hook"), 1, "a duplicate sends nothing")
	d.deliverDue()
}

func TestIngestSourceEventTakesOnlyTheEventsOfSources(t *testing.T) {
	t.Parallel()
	d := newSendingHarness(t)
	_, err := d.svc.IngestSourceEvent(context.Background(), faucet.Event{Source: "github", DeliveryID: "d", Type: "ci.run_completed", RepoID: 1, Data: raw(map[string]any{})}, time.Now())
	require.ErrorContains(t, err, "no webhook source")
	_, err = d.svc.IngestSourceEvent(context.Background(), faucet.Event{Source: "notes", SourceID: 99, DeliveryID: "d", Type: "notes", Data: raw(map[string]any{})}, time.Now())
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
}
