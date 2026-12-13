package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestOVHCatalogAndHourlyCreate(t *testing.T) {
	purchases := make(chan map[string]any, 4)
	var catalogAvailable atomic.Bool
	catalogAvailable.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /auth/time":
			fmt.Fprintln(w, time.Now().Unix())
		case "GET /cloud/project/project/region":
			io.WriteString(w, `["GRA9","BHS5"]`)
		case "GET /cloud/project/project/flavor":
			if r.URL.Query().Get("region") != "GRA9" {
				t.Error("flavor request missing GRA9 filter")
			}
			io.WriteString(w, `[
				{"id":"f1","name":"b3-8","region":"GRA9","available":true,"osType":"linux","planCodes":{"hourly":"b3-8.consumption"}},
				{"id":"f2","name":"b3-8","region":"BHS5","available":true,"osType":"linux","planCodes":{"hourly":"b3-8.consumption.LZ"}},
				{"id":"f3","name":"b3-16","region":"GRA9","available":false,"osType":"linux"},
				{"id":"f4","name":"windows","region":"GRA9","available":true,"osType":"windows"}
			]`)
		case "GET /me":
			io.WriteString(w, `{"ovhSubsidiary":"CA","currency":{"code":"CAD"}}`)
		case "GET /order/catalog/formatted/cloudPlans":
			if r.URL.Query().Get("ovhSubsidiary") != "CA" || r.Header.Get("X-Ovh-Signature") != "" {
				t.Error("public catalog should use the account subsidiary and an unsigned request")
			}
			if !catalogAvailable.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"plans":[{"planCode":"b3-8.consumption","prices":[
				{"planCode":"b3-8.consumption@month","period":"month","formattedPrice":"$65.70"},
				{"planCode":"b3-8.consumption","period":"hour","catalog":true,"formattedPrice":"$0.090"}
			]}]}`)
		case "GET /cloud/project/project/image":
			if q := r.URL.Query(); q.Get("region") != "GRA9" || q.Get("osType") != "linux" {
				t.Errorf("image query = %v", q)
			}
			io.WriteString(w, `[
				{"id":"im1","name":"Ubuntu 24.04","region":"GRA9","status":"active"},
				{"id":"im2","name":"Other region","region":"BHS5","status":"active"},
				{"id":"im3","name":"Saving","region":"GRA9","status":"saving"}
			]`)
		case "GET /cloud/project/project/sshkey":
			io.WriteString(w, `[{"id":"key","publicKey":"ssh-ed25519 AAAA another-comment"}]`)
		case "POST /cloud/project/project/instance":
			var purchase map[string]any
			if err := json.NewDecoder(r.Body).Decode(&purchase); err != nil {
				t.Error(err)
			}
			purchases <- purchase
			io.WriteString(w, `{"id":"instance","name":"test","region":"GRA9","status":"BUILDING"}`)
		default:
			t.Errorf("unexpected OVH call: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	creds, _ := json.Marshal(ovhCreds{Endpoint: api.URL, ProjectID: "project", ApplicationKey: "app", ApplicationSecret: "secret", ConsumerKey: "consumer"})
	p, err := New("ovh", creds)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	regions, err := p.Regions(ctx)
	if err != nil || len(regions) != 2 || regions[0].ID != "GRA9" {
		t.Fatalf("regions = %+v, %v", regions, err)
	}
	plans, err := p.Plans(ctx, "GRA9")
	if err != nil || len(plans) != 1 || plans[0].ID != "f1" || plans[0].PriceHourlyDisplay != "$0.090 CAD" {
		t.Fatalf("plans = %+v, %v", plans, err)
	}
	catalogAvailable.Store(false)
	plans, err = p.Plans(ctx, "GRA9")
	if err != nil || len(plans) != 1 || plans[0].PriceHourlyDisplay != "" {
		t.Fatalf("plans during catalog outage = %+v, %v", plans, err)
	}
	images, err := p.(*OVH).Images(ctx, "GRA9")
	if err != nil || !reflect.DeepEqual(images, []Option{{ID: "im1", Name: "Ubuntu 24.04"}}) {
		t.Fatalf("images = %+v, %v", images, err)
	}
	req := CreateRequest{Region: "GRA9", Plan: "f3"}
	if _, err := p.Create(ctx, req); !IsCapacityErr(err) || len(purchases) != 0 {
		t.Fatalf("unavailable plan: %v, requests %d", err, len(purchases))
	}
	req = CreateRequest{Name: "test", Region: "GRA9", Plan: "b3-8", Image: "im2"}
	if _, err := p.Create(ctx, req); err == nil || len(purchases) != 0 {
		t.Fatalf("wrong-region image: %v, requests %d", err, len(purchases))
	}
	req.Image, req.SSHPublicKey, req.UserData = "", "ssh-ed25519 AAAA test", "#cloud-config"
	inst, err := p.Create(ctx, req)
	if err != nil || len(purchases) != 1 {
		t.Fatalf("create = %+v, %v, requests %d", inst, err, len(purchases))
	}
	purchase := <-purchases
	want := map[string]any{"name": "test", "region": "GRA9", "flavorId": "f1", "imageId": "im1", "sshKeyId": "key", "userData": "#cloud-config", "monthlyBilling": false}
	if inst.Ref != "instance" || !reflect.DeepEqual(purchase, want) {
		t.Fatalf("create = %+v, %v, body %+v", inst, err, purchase)
	}
}
