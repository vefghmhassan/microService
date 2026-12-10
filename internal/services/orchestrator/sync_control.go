package orchestrator

import (
	"context"
	"strconv"
	"sync"

	"microserver/internal/jobs"
	"microserver/internal/services/settings"
)

var syncJobKinds = map[string]bool{
	KindAdsSync: true, KindSmartSync: true, KindNodeSync: true, KindSync: true, KindSyncAll: true,
}

func (o *Orchestrator) SyncJobsPaused() bool {
	return o.Settings.Bool(settings.SyncJobsPaused)
}

func (o *Orchestrator) SetSyncJobsPaused(paused bool) error {
	o.syncControlMu.Lock()
	defer o.syncControlMu.Unlock()
	wasPaused := o.SyncJobsPaused()
	if wasPaused != paused {
		if err := o.Settings.Set(map[string]string{settings.SyncJobsPaused: strconv.FormatBool(paused)}); err != nil {
			return err
		}
	}
	if paused {
		if err := o.Engine.CancelKinds(syncJobKinds); err != nil {
			return err
		}
	} else if wasPaused {
		o.QueueSmartSync(true)
		o.QueueNodeSync()
	}
	o.Engine.Broker.Publish(jobs.Event{Type: "job"})
	return nil
}

// Let canceled jobs leave the publication queue without waiting for the job
// currently holding the lock to finish its network requests.
type publicationMutex struct {
	once sync.Once
	held chan struct{}
}

func (m *publicationMutex) LockContext(ctx context.Context) error {
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case m.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	}
}

func (m *publicationMutex) Lock()   { _ = m.LockContext(context.Background()) }
func (m *publicationMutex) Unlock() { <-m.held }
