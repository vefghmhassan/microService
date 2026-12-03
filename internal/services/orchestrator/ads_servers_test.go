package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/destination"
)

func TestAdsCatalogSelectionAndHealth(t *testing.T) {
	o, _, _, _, acc, _ := setup(t)
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	add := func(name, address, status string) uint {
		t.Helper()
		row := models.Server{
			Name: name, IPv4: address, UploadedAt: &now, UploadedIP: address, Status: status,
			UploadedInbounds: joinIDs(uploadIDs(snap)), Role: models.RoleNode, ProviderAccountID: acc.ID,
		}
		if err := o.DB.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	first := add("one", "192.0.2.11", models.ServerActive)
	second := add("two", "192.0.2.12", models.ServerActive)
	add("outside", "192.0.2.13", models.ServerActive)
	filtered := add("filtered", "192.0.2.14", models.ServerFiltered)
	if err := o.DB.Create(&models.SmartProfile{
		Name: "smart-selected", Enabled: true, Scope: models.SmartScopeAll, Family: models.FamilyBoth,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := o.DB.Create(&models.BalancerMode{Name: "mode-selected", Enabled: true, AdsMode: models.AdsBoth}).Error; err != nil {
		t.Fatal(err)
	}
	d := models.Destination{ID: 1, AdsMode: models.AdsBoth}
	build := func(ids ...uint) []destination.ManagedAdsConfig {
		t.Helper()
		p := WithAdsServerIDs(models.AdsServerPolicy{}, ids)
		got, err := o.adsConfigs(context.Background(), snap, d, splitIDs(p.ServerIDs))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	initial := build(first, second, filtered)
	if len(initial) != 4 {
		t.Fatalf("got %d configs, want two direct, one smart, and one balancer", len(initial))
	}
	for _, c := range initial {
		if !strings.Contains(c.Name, "-ads") || strings.Contains(c.Link, "192.0.2.13") || strings.Contains(c.Link, "192.0.2.14") {
			t.Fatalf("unexpected source in %q", c.Name)
		}
		if strings.HasPrefix(c.Key, "smart/") || strings.HasPrefix(c.Key, "balancer/") {
			if !strings.Contains(c.Link, "192.0.2.11") || !strings.Contains(c.Link, "192.0.2.12") {
				t.Fatalf("%q did not use both selected servers", c.Name)
			}
		}
	}
	if err := o.DB.Model(&models.Server{}).Where("id = ?", first).Update("ipv4", "192.0.2.21").Error; err != nil {
		t.Fatal(err)
	}
	rotated := build(first)
	if len(rotated) != 3 || rotated[0].Key != initial[0].Key || !strings.Contains(rotated[0].Link, "192.0.2.21") {
		t.Fatalf("rotation changed the key or kept the old IP: %+v", rotated)
	}
	if err := o.DB.Model(&models.Server{}).Where("id = ?", first).Update("status", models.ServerStopped).Error; err != nil {
		t.Fatal(err)
	}
	if result := build(first, filtered); len(result) != 0 {
		t.Fatalf("expected no ads candidates when every selected server is unavailable, got %d", len(result))
	}
}

func TestAdsPolicyRespectsDestinationModes(t *testing.T) {
	o, _, _, _, _, _ := setup(t)
	rows := []models.Destination{
		{Name: "normal", AdsMode: models.AdsNormal, Enabled: true},
		{Name: "ads", AdsMode: models.AdsOnly, Enabled: true},
		{Name: "both", AdsMode: models.AdsBoth, Enabled: true},
		{Name: "disabled", AdsMode: models.AdsBoth, Enabled: false},
	}
	if err := o.DB.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	policy := models.AdsServerPolicy{ID: 1, Enabled: true}
	if err := o.DB.Create(&policy).Error; err != nil {
		t.Fatal(err)
	}
	got, err := ManagedAdsDestinations(o.DB)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[rows[1].ID] || !got[rows[2].ID] {
		t.Fatalf("wrong destinations: %+v", got)
	}
	if err := o.DB.Create(&models.AdsDestinationSync{DestinationID: rows[2].ID, Claimed: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := o.DB.Model(&policy).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	got, err = ManagedAdsDestinations(o.DB)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[rows[2].ID] {
		t.Fatalf("the destination being released must still use managed ads: %+v", got)
	}
}
