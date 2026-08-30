package gateway

import (
	"sync"

	"github.com/bejix/upstream-ops/backend/storage"
)

// acquireKeyConcurrency reserves one in-flight inference slot for key. A
// false result means the caller must return 429 without contacting upstream.
// The returned release function is idempotent, which keeps error paths and
// deferred stream cleanup safe.
func (rt *Runtime) acquireKeyConcurrency(key *storage.GatewayKey) (release func(), ok bool) {
	if rt == nil || rt.Service == nil || key == nil || key.Concurrency <= 0 {
		return func() {}, true
	}
	limit := key.Concurrency
	rt.keyConcurrencyMu.Lock()
	if rt.keyConcurrencyInFlight[key.ID] >= limit {
		rt.keyConcurrencyMu.Unlock()
		return nil, false
	}
	rt.keyConcurrencyInFlight[key.ID]++
	rt.keyConcurrencyMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			rt.keyConcurrencyMu.Lock()
			if active := rt.keyConcurrencyInFlight[key.ID]; active <= 1 {
				delete(rt.keyConcurrencyInFlight, key.ID)
			} else {
				rt.keyConcurrencyInFlight[key.ID] = active - 1
			}
			rt.keyConcurrencyMu.Unlock()
		})
	}, true
}
