package orchestrator

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/providers"
	"microserver/internal/services/secret"
)

type ovhJobAPI struct {
	mu             sync.Mutex
	instances      map[string]string
	posts          int
	deletes        []string
	dropFirst      bool
	failDeleteOnce string
}

func (a *ovhJobAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/cloud/project/project")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	instance := func(ref, name string) map[string]any {
		return map[string]any{"id": ref, "name": name, "region": "GRA9", "status": "ACTIVE",
			"ipAddresses": []map[string]any{{"ip": "192.0.2." + strings.TrimPrefix(ref, "instance-"), "type": "public", "version": 4}}}
	}
	switch {
	case path == "/auth/time":
		write(time.Now().Unix())
	case r.Method == http.MethodGet && path == "/flavor":
		io.WriteString(w, `[{"id":"plan","name":"b3-8","region":"GRA9","available":true,"osType":"linux"}]`)
	case r.Method == http.MethodGet && path == "/image":
		io.WriteString(w, `[{"id":"image","name":"Ubuntu 24.04","region":"GRA9","status":"active"}]`)
	case r.Method == http.MethodGet && path == "/sshkey":
		io.WriteString(w, `[]`)
	case r.Method == http.MethodPost && path == "/sshkey":
		io.WriteString(w, `{"id":"key"}`)
	case r.Method == http.MethodPost && path == "/instance":
		var req struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.posts++
		ref := fmt.Sprintf("instance-%d", a.posts)
		a.instances[ref] = req.Name
		if a.dropFirst && a.posts == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		write(instance(ref, req.Name))
	case r.Method == http.MethodGet && path == "/instance":
		list := make([]map[string]any, 0, len(a.instances))
		for ref, name := range a.instances {
			list = append(list, instance(ref, name))
		}
		write(list)
	case strings.HasPrefix(path, "/instance/"):
		ref := strings.TrimPrefix(path, "/instance/")
		name, ok := a.instances[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodDelete {
			if a.failDeleteOnce == ref {
				a.failDeleteOnce = ""
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			delete(a.instances, ref)
			a.deletes = append(a.deletes, ref)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		write(instance(ref, name))
	default:
		http.NotFound(w, r)
	}
}

func setupOVHJobs(t *testing.T, api *ovhJobAPI) (*Orchestrator, *models.ProviderAccount, *providers.OVH) {
	t.Helper()
	apiServer := httptest.NewServer(api)
	t.Cleanup(apiServer.Close)
	o, _, _, _, _, _ := setup(t)
	creds, _ := json.Marshal(map[string]string{
		"endpoint": apiServer.URL, "project_id": "project",
		"application_key": "app", "application_secret": "secret", "consumer_key": "consumer",
	})
	acc := &models.ProviderAccount{Name: "OVH", Type: "ovh", Enabled: true, DefaultRegion: "GRA9", DefaultPlan: "plan", Credentials: secret.String(creds)}
	if err := o.DB.Create(acc).Error; err != nil {
		t.Fatal(err)
	}
	p, err := providers.New("ovh", creds)
	if err != nil {
		t.Fatal(err)
	}
	o.Provider = func(*models.ProviderAccount) (providers.Provider, error) { return p, nil }
	return o, acc, p.(*providers.OVH)
}

func TestOVHProvisionRecoversLostResponseThenRotatesAndDeletes(t *testing.T) {
	api := &ovhJobAPI{instances: map[string]string{}, dropFirst: true, failDeleteOnce: "instance-1"}
	o, acc, _ := setupOVHJobs(t, api)
	job, err := o.Engine.Enqueue(KindProvision, nil, ProvisionParams{AccountID: acc.ID}, "test")
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, o, job.ID)
	if done.Status != models.JobDone || done.ServerID == nil {
		t.Fatalf("provision: %s %s", done.Status, done.Error)
	}
	var s models.Server
	if err := o.DB.First(&s, *done.ServerID).Error; err != nil {
		t.Fatal(err)
	}
	if s.ProviderRef != "instance-1" || s.OVHCreateIntent != "" || s.Status != models.ServerActive || s.XUIPort == 0 {
		t.Fatalf("provisioned server: ref=%s pending=%v status=%s panel=%d", s.ProviderRef, s.OVHCreateIntent != "", s.Status, s.XUIPort)
	}
	job, err = o.Engine.Enqueue(KindRotate, &s.ID, RotateParams{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobFailed || !strings.Contains(done.Error, "deleting instance-1") {
		t.Fatalf("first rotate: %s %s", done.Status, done.Error)
	}
	job, err = o.Engine.Enqueue(KindRotate, &s.ID, RotateParams{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("rotate: %s %s", done.Status, done.Error)
	}
	if err := o.DB.First(&s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.ProviderRef != "instance-2" || s.IPv4 != "192.0.2.2" || s.XUIPort == 0 || s.OVHCreateIntent != "" {
		t.Fatalf("rotated server: ref=%s IP=%s panel=%d pending=%v", s.ProviderRef, s.IPv4, s.XUIPort, s.OVHCreateIntent != "")
	}
	job, err = o.DeleteServer(s.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("delete: %s %s", done.Status, done.Error)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.posts != 2 || !reflect.DeepEqual(api.deletes, []string{"instance-1", "instance-2"}) || len(api.instances) != 0 {
		t.Fatalf("OVH posts=%d deletes=%v remaining=%v", api.posts, api.deletes, api.instances)
	}
}

func TestOVHAutoProvisionRecoversPersistedCandidate(t *testing.T) {
	const instanceName = "interrupted-ms-123456"
	api := &ovhJobAPI{instances: map[string]string{"instance-1": instanceName}, posts: 1}
	o, acc, p := setupOVHJobs(t, api)
	loc := models.Location{ProviderAccountID: acc.ID, Region: "GRA9", Plan: "plan", Capacity: 1, Enabled: true}
	if err := o.DB.Create(&loc).Error; err != nil {
		t.Fatal(err)
	}
	job, err := o.Engine.CreateQueued(o.DB, KindProvisionAuto, nil, AutoParams{Count: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	s := models.Server{
		Name: "interrupted", ProviderAccountID: acc.ID, Region: loc.Region, Plan: loc.Plan, Status: models.ServerCreating, LocationID: loc.ID,
		OVHProvisionSlot: fmt.Sprintf("job:%d:location:%d:%d:%s:0", job.ID, loc.ID, acc.ID, loc.Region),
		OVHCreateIntent:  p.CreateScope() + "/" + instanceName,
	}
	if err := o.DB.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	o.Engine.Dispatch(job)
	if done := waitJob(t, o, job.ID); done.Status != models.JobDone {
		t.Fatalf("auto provision: %s %s", done.Status, done.Error)
	}
	var install models.Job
	if err := o.DB.Where("server_id = ? AND kind = ?", s.ID, KindInstall).First(&install).Error; err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, o, install.ID); done.Status != models.JobDone {
		t.Fatalf("install: %s %s", done.Status, done.Error)
	}
	if err := o.DB.First(&s, s.ID).Error; err != nil {
		t.Fatal(err)
	}
	if s.ProviderRef != "instance-1" || s.OVHCreateIntent != "" || s.Status != models.ServerActive {
		t.Fatalf("recovered server: ref=%s pending=%v status=%s", s.ProviderRef, s.OVHCreateIntent != "", s.Status)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.posts != 1 {
		t.Fatalf("OVH posts = %d, want the original single purchase", api.posts)
	}
}
