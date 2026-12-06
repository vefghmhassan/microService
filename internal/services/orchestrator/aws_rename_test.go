package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/xui"
)

type recordingAWSRename struct {
	awsTestDest
	mu              sync.Mutex
	names           map[string]string
	missingAds      bool
	failPreviewOnce bool
	failApplyOnce   bool
}

func (d *recordingAWSRename) ApplyAWSConfigs(_ context.Context, req destination.AWSConfigsRequest) (map[string]uint, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.Ads && d.missingAds {
		if !req.Preview || !req.AllowMissingMode {
			return nil, errors.New("Ads rows do not exist on this destination")
		}
		return map[string]uint{}, nil
	}
	if req.Preview && d.failPreviewOnce {
		d.failPreviewOnce = false
		return nil, errors.New("name already in use")
	}
	if !req.Preview && d.failApplyOnce {
		d.failApplyOnce = false
		return nil, errors.New("destination timeout")
	}
	result := map[string]uint{}
	for i, config := range req.Configs {
		result[config.Key] = uint(i + 100)
	}
	if !req.Preview && !req.Create && !maps.Equal(result, req.ExpectedIDs) {
		return nil, errors.New("destination records were not verified")
	}
	if !req.Preview {
		for _, config := range req.Configs {
			d.names[config.Key] = config.Name
		}
	}
	return result, nil
}

func TestAWSRenameUsesNormalConfigsWhenOnlyAdsIsRecorded(t *testing.T) {
	o, _, panel, _, _, s := setupAWS(t, "aws_lightsail")
	dest := &recordingAWSRename{names: map[string]string{}, missingAds: true}
	o.Dests = func() []NamedDest {
		return []NamedDest{{ID: 11, Name: "vpn-pannel", Ads: []bool{false, true}, Destination: dest}}
	}
	template := models.InboundTemplate{Remark: "aws", Scope: InboundAWS, Port: 443, Protocol: "vless", Enabled: true, Upload: true}
	if err := o.DB.Create(&template).Error; err != nil {
		t.Fatal(err)
	}
	panel.inbounds = []xui.Inbound{{ID: 1, Port: 443, Remark: "[ms] aws", Protocol: "vless", Enable: true,
		Settings: `{"clients":[{"id":"identity-1","email":"one"},{"id":"identity-2","email":"two"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`}}
	if err := o.DB.Model(s).Updates(map[string]any{"aws_config_numbers": "", "uploaded_ip": s.IPv4,
		"uploaded_at": time.Now(), "aws_publications": `{"11":[true]}`}).Error; err != nil {
		t.Fatal(err)
	}
	job, err := o.QueueAWSRename(s, "US-sm2", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, o, job.ID); got.Status != models.JobDone {
		t.Fatalf("rename status=%s error=%q", got.Status, got.Error)
	}
	if err := o.DB.First(s, s.ID).Error; err != nil || s.Name != "US-sm2" {
		t.Fatalf("server name=%q err=%v", s.Name, err)
	}
	names := dest.storedNames()
	want := map[string]string{awsDestKey(s, 1, false): "US-sm2-1", awsDestKey(s, 2, false): "US-sm2-2"}
	if !maps.Equal(names, want) {
		t.Fatalf("normal destination records were not renamed: %v", names)
	}
}

func (d *recordingAWSRename) storedNames() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.names)
}

func TestAWSRenamePreflightRetryAndUpload(t *testing.T) {
	o, _, panel, _, _, s := setupAWS(t, "aws_lightsail")
	first := &recordingAWSRename{names: map[string]string{}}
	second := &recordingAWSRename{names: map[string]string{}, failPreviewOnce: true, failApplyOnce: true}
	o.Dests = func() []NamedDest {
		return []NamedDest{{ID: 11, Name: "first panel", Destination: first}, {ID: 12, Name: "second panel", Destination: second}}
	}
	for _, spec := range []struct {
		port   int
		upload bool
	}{{443, true}, {2053, true}, {8443, false}} {
		template := models.InboundTemplate{Remark: fmt.Sprint(spec.port), Scope: InboundAWS, Port: spec.port, Protocol: "vless", Enabled: true, Upload: spec.upload}
		if err := o.DB.Create(&template).Error; err != nil {
			t.Fatal(err)
		}
	}
	panel.inbounds = nil
	for _, port := range []int{8443, 2053, 443} {
		panel.inbounds = append(panel.inbounds, xui.Inbound{ID: port, Port: port, Remark: fmt.Sprintf("[ms] %d", port), Protocol: "vless", Enable: true,
			Settings: `{"clients":[{"id":"shared-identity","email":"aws-1-812d"}]}`, StreamSettings: `{"network":"tcp","security":"none"}`})
	}
	if err := o.DB.Model(s).Updates(map[string]any{"aws_config_numbers": "", "uploaded_ip": s.IPv4,
		"uploaded_at": time.Now(), "aws_publications": `{"11":[false],"12":[false]}`}).Error; err != nil {
		t.Fatal(err)
	}
	var current models.Server
	refresh := func() {
		t.Helper()
		if err := o.DB.First(&current, s.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	rename := func(status, detail string) {
		t.Helper()
		refresh()
		job, err := o.QueueAWSRename(&current, "Frankfurt-01", "test")
		if err != nil {
			t.Fatal(err)
		}
		if got := waitJob(t, o, job.ID); got.Status != status || !strings.Contains(got.Error, detail) {
			t.Fatalf("rename status=%s error=%q", got.Status, got.Error)
		}
		refresh()
	}
	rename(models.JobFailed, "name already in use")
	if current.Name != s.Name || current.AWSConfigNumbers != "" || len(first.storedNames()) != 0 {
		t.Fatal("conflicting destination partially changed the server")
	}
	rename(models.JobFailed, "second panel: destination timeout")
	if current.Name != "Frankfurt-01" || len(first.storedNames()) != 2 || len(second.storedNames()) != 0 {
		t.Fatal("partial result was not reflected accurately")
	}
	rename(models.JobDone, "")
	if !maps.Equal(first.storedNames(), second.storedNames()) || len(first.storedNames()) != 2 {
		t.Fatal("retry did not sync the same two config identities")
	}
	links, _, _, err := o.AWSConfigLinks(context.Background(), &current)
	if err != nil || len(links) != 3 {
		t.Fatalf("visible configs: %d, %v", len(links), err)
	}
	for i, link := range links {
		u, err := url.Parse(link.URL)
		if err != nil || link.Name != fmt.Sprintf("Frankfurt-01-%d", i+1) || link.Name != u.Fragment || link.Email != "aws-1-812d" || u.User.Username() != "shared-identity" {
			t.Fatalf("unexpected visible config: name=%q, client=%q, error=%v", link.Name, link.Email, err)
		}
	}
	before := first.storedNames()
	job, err := o.Engine.Enqueue(KindUpload, &s.ID, uploadParams{BaseName: "ignored-old-prefix"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, o, job.ID); got.Status != models.JobDone {
		t.Fatal(got.Error)
	}
	if !maps.Equal(before, first.storedNames()) || !maps.Equal(before, second.storedNames()) {
		t.Fatal("re-upload changed the numbered config identities")
	}
}

func TestAWSConfigSlotKeepsNumberAcrossJSONAndNewIP(t *testing.T) {
	s := &models.Server{IPv4: "192.0.2.10"}
	old := "vless://test@192.0.2.10:443?security=none&type=tcp#old"
	first, err := awsConfigSlot(s, old)
	if err != nil {
		t.Fatal(err)
	}
	s.IPv4 = "192.0.2.11"
	converted := `{"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"192.0.2.11","port":443,"users":[{"id":"test"}]}]}}],"remarks":"new"}`
	next, err := awsConfigSlot(s, converted)
	if err != nil || first != next {
		t.Fatalf("identity changed across address and export format: %v", err)
	}
}
