package orchestrator

import (
	"errors"
	"sync"
	"testing"
	"time"

	"microserver/internal/jobs"
	"microserver/internal/models"
	"microserver/internal/services/settings"
)

func TestPauseSyncJobsCancelsQueueAndPublicationWaiters(t *testing.T) {
	o, _, _, _, _, _ := setup(t)
	unlock := sync.OnceFunc(o.LockPublication())
	defer unlock()

	started := o.Engine.Broker.Subscribe()
	defer o.Engine.Broker.Unsubscribe(started)
	blocked := make([]uint, 0, 3)
	for _, kind := range []string{KindAdsSync, KindSmartSync} {
		j, err := o.Engine.Enqueue(kind, nil, nil, "test")
		if err != nil {
			t.Fatal(err)
		}
		blocked = append(blocked, j.ID)
		deadline := time.After(5 * time.Second)
		waiting := true
		for waiting {
			select {
			case event := <-started:
				if event.JobID == j.ID {
					if job, ok := event.Data.(models.Job); ok && job.Status == models.JobRunning {
						waiting = false
					}
				}
			case <-deadline:
				t.Fatalf("%s did not start while publication was locked", kind)
			}
		}
	}
	queued, err := o.Engine.Enqueue(KindNodeSync, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	blocked = append(blocked, queued.ID)
	if err := o.SetSyncJobsPaused(true); err != nil {
		t.Fatal(err)
	}
	for _, id := range blocked {
		if job := waitJob(t, o, id); job.Status != models.JobCanceled {
			t.Fatalf("job %d did not cancel: %s", id, job.Status)
		}
	}
	if _, err := o.Engine.Enqueue(KindAdsSync, nil, nil, "auto"); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("automatic sync was admitted while paused: %v", err)
	}
	other, err := o.Engine.Enqueue(KindCheckAll, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, o, other.ID); job.Status != models.JobDone {
		t.Fatalf("unrelated job was affected: %s", job.Status)
	}
	stored, err := settings.New(o.DB)
	if err != nil || !stored.Bool(settings.SyncJobsPaused) {
		t.Fatalf("pause did not persist: %v", err)
	}
	if err := o.SetSyncJobsPaused(false); err != nil {
		t.Fatal(err)
	}
	resumed, err := o.Engine.Enqueue(KindAdsSync, nil, nil, "test")
	if err != nil {
		t.Fatalf("sync was rejected after resume: %v", err)
	}
	unlock()
	if job := waitJob(t, o, resumed.ID); job.Status != models.JobDone {
		t.Fatalf("sync did not finish after resume: %s", job.Status)
	}
}
