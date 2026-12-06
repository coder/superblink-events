package faucet

import (
	"cmp"
	"context"
	"time"

	"cdr.dev/slog/v3"
)

const (
	// ingestRunTimeout ends a run inside a webhook request this long after the
	// request arrived, so GitHub gets its answer well inside the 10 seconds
	// that it waits for one.
	ingestRunTimeout = 8 * time.Second
	// ingestTimeToStart is the least time left on that deadline to start a
	// read or an attempt. A request takes up to callbackRequestTimeout and a
	// second more, so an attempt that starts in the first second ends before
	// the deadline, and the deadline never cuts one short.
	ingestTimeToStart = 7 * time.Second
	// maxIngestClaims is the most attempts that one webhook request makes.
	maxIngestClaims = 8
)

// ingestRun is the run inside a webhook request that stored an event. It
// takes at most as many attempts as the request queued deliveries, and leaves
// the gaps and the sweeps to DeliverDue. It records each result by its
// deadline too, so a slow store cannot hold GitHub's answer past it: a result
// that it could not record leaves the delivery to DeliverDue after the lease.
var ingestRun = runLimits{
	claims: maxIngestClaims, workers: maxIngestClaims, scanBatches: 1,
	startRead: ingestTimeToStart, startSend: ingestTimeToStart,
}

// sendOnIngest sends, before the webhook request answers, the deliveries
// that the event it stored queued. queue queues them, or counts the ones the
// ingest queued, and returns how many. The run ends ingestRunTimeout after
// started, the moment the request arrived, and GitHub dropping the request
// does not cut an attempt short. A failure is logged and leaves the answer
// alone: the event is stored, and DeliverDue sends what the run did not.
func (s *Service) sendOnIngest(req context.Context, started time.Time, logger slog.Logger, queue func(context.Context, *deliveryRun) (int, error)) {
	if s.webhook == nil || !s.webhook.sendOnIngest {
		return
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(req), started.Add(ingestRunTimeout))
	defer cancel()
	run := s.newRun(ingestRun)
	queued, err := queue(ctx, run)
	if err = run.unlessEnded(ctx, err); err == nil && queued > 0 {
		run.limits.claims = min(queued, ingestRun.claims)
		run.limits.workers = run.limits.claims
		err = run.send(ctx)
	}
	if err = cmp.Or(run.scanErr, err); err != nil {
		logger.Error(ctx, "the run at ingest failed, the scheduled run sends what it left", slog.Error(err))
	}
	run.logResult(ctx, logger, "deliveries run at ingest")
}

// scanStored queues the deliveries of a typed event, which the scan of the
// subscriptions makes, as it does in DeliverDue.
func scanStored(ctx context.Context, run *deliveryRun) (int, error) {
	err := run.enqueue(ctx)
	return run.result.Enqueued, err
}
