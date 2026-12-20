package crawler

import (
	"context"
	"slices"

	"github.com/naiba/proxyinabox"
)

type candidateBatch struct {
	source  string
	proxies []proxyinabox.Proxy
}

// Only the dispatcher owns the queue. Each nonempty source has exactly one turn
// in the rotation, regardless of its refresh rate, batch size or past yield.
type candidateQueue []candidateBatch

func (q candidateQueue) refresh(update candidateBatch) candidateQueue {
	index := slices.IndexFunc(q, func(b candidateBatch) bool { return b.source == update.source })
	if index >= 0 {
		// Release only unsent endpoints. Workers own their reservations until done.
		for _, p := range q[index].proxies {
			releaseQueuedCandidate(p.URI())
		}
	}
	update.proxies = admitCandidates(update.source, update.proxies)
	switch {
	case index < 0 && len(update.proxies) > 0:
		return append(q, update)
	case index >= 0 && len(update.proxies) == 0:
		return slices.Delete(q, index, index+1)
	case index >= 0:
		q[index] = update // A refresh does not move the source to the back.
	}
	return q
}

func (q candidateQueue) sent() candidateQueue {
	batch := q[0]
	q[0] = candidateBatch{}
	q = q[1:]
	updateSourceCandidateCounter(batch.source, func(c *sourceCandidateCounter) { c.pending-- })
	batch.proxies = batch.proxies[1:]
	if len(batch.proxies) > 0 {
		q = append(q, batch)
	}
	return q
}

// A blocked worker handoff never disables receipt of a fresh source snapshot.
func dispatchCandidates(ctx context.Context, updates <-chan candidateBatch, jobs chan<- proxyinabox.Proxy) {
	var q candidateQueue
	defer func() {
		for _, batch := range q {
			for _, p := range batch.proxies {
				releaseQueuedCandidate(p.URI())
			}
			updateSourceCandidateCounter(batch.source, func(c *sourceCandidateCounter) { c.pending = 0 })
		}
	}()
	for {
		var out chan<- proxyinabox.Proxy
		var next proxyinabox.Proxy
		if len(q) > 0 {
			out, next = jobs, q[0].proxies[0]
		}
		select {
		case <-ctx.Done():
			return
		case update, ok := <-updates:
			if !ok {
				return
			}
			q = q.refresh(update)
		case out <- next:
			q = q.sent()
		}
	}
}
