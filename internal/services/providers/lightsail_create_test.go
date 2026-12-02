package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lightsail/types"
)

func TestLightsailCatalogReadsZonesAndPaginatedHardware(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			IncludeAvailabilityZones bool
			PageToken                string
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, action, _ := strings.Cut(req.Header.Get("X-Amz-Target"), ".")
		switch action {
		case "GetRegions":
			if !in.IncludeAvailabilityZones {
				t.Error("zones omitted from GetRegions input")
			}
			fmt.Fprint(w, `{"regions":[{"name":"eu-west-1","displayName":"Ireland","availabilityZones":[{"zoneName":"eu-west-1b","state":"available"},{"zoneName":"eu-west-1c","state":"unavailable"},{"zoneName":"eu-west-1a","state":"available"}]}]}`)
		case "GetBlueprints":
			if in.PageToken == "" {
				fmt.Fprint(w, `{"nextPageToken":"images-2","blueprints":[{"blueprintId":"ubuntu_24","name":"Ubuntu 24","isActive":true,"platform":"LINUX_UNIX","type":"os","minPower":500},{"blueprintId":"wordpress","isActive":true,"platform":"LINUX_UNIX","type":"app"},{"blueprintId":"freebsd_13","isActive":true,"platform":"LINUX_UNIX","type":"os"}]}`)
			} else {
				fmt.Fprint(w, `{"blueprints":[{"blueprintId":"debian_12","name":"Debian","version":"12","isActive":true,"platform":"LINUX_UNIX","type":"os"},{"blueprintId":"old","isActive":false,"platform":"LINUX_UNIX","type":"os"}]}`)
			}
		case "GetBundles":
			if in.PageToken == "" {
				fmt.Fprint(w, `{"nextPageToken":"plans-2","bundles":[{"bundleId":"small","name":"Small","isActive":true,"supportedPlatforms":["LINUX_UNIX"],"publicIpv4AddressCount":1,"price":12,"cpuCount":2,"ramSizeInGb":2,"diskSizeInGb":60,"transferPerMonthInGb":3000,"power":700},{"bundleId":"windows","isActive":true,"supportedPlatforms":["WINDOWS"]},{"bundleId":"ipv6","isActive":true,"supportedPlatforms":["LINUX_UNIX"],"publicIpv4AddressCount":0}]}`)
			} else {
				fmt.Fprint(w, `{"bundles":[{"bundleId":"nano","name":"Nano","isActive":true,"supportedPlatforms":["LINUX_UNIX"],"price":5,"cpuCount":2,"ramSizeInGb":0.5,"diskSizeInGb":20,"transferPerMonthInGb":1000,"power":298}]}`)
			}
		default:
			t.Errorf("unexpected AWS action %s", action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fixture", "fixture", ""),
	}}
	ctx := context.Background()
	regions, err := p.Regions(ctx)
	if err != nil || len(regions) != 1 || !reflect.DeepEqual(regions[0].Zones, []string{"eu-west-1a", "eu-west-1b"}) {
		t.Fatalf("regions = %#v, %v", regions, err)
	}
	catalog, err := p.LightsailCatalog(ctx, "eu-west-1")
	if err != nil || len(catalog.Images) != 2 || catalog.Images[0].ID != "debian_12" || catalog.Images[0].Version != "12" || catalog.Images[1].MinPower != 500 {
		t.Fatalf("images = %#v, %v", catalog.Images, err)
	}
	if len(catalog.Plans) != 2 {
		t.Fatalf("plans = %#v", catalog.Plans)
	}
	nano := catalog.Plans[0]
	if nano.ID != "nano" || nano.CPUCount != 2 || nano.RAMGB != 0.5 || nano.DiskGB != 20 || nano.TransferGB != 1000 || nano.PriceMonth != 5 || nano.Power != 298 {
		t.Fatalf("nano = %#v", nano)
	}
}

func TestLightsailCreateSendsSelectionAndChecksOwnership(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, action, _ := strings.Cut(req.Header.Get("X-Amz-Target"), ".")
		switch action {
		case "CreateInstances":
			var in struct {
				InstanceNames                                                    []string
				AvailabilityZone, BlueprintID, BundleID, UserData, IPAddressType string
				Tags                                                             []struct{ Key, Value string }
			}
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !reflect.DeepEqual(in.InstanceNames, []string{"server"}) || in.AvailabilityZone != "eu-west-1a" ||
				in.BlueprintID != "debian_12" || in.BundleID != "nano" || in.UserData != "launch script" || in.IPAddressType != "ipv4" ||
				len(in.Tags) != 1 || in.Tags[0].Key != lightsailProvisionTag || in.Tags[0].Value != "owner" ||
				!strings.Contains(req.Header.Get("Authorization"), "/eu-west-1/lightsail/aws4_request") {
				t.Errorf("create input = %#v", in)
			}
			fmt.Fprint(w, `{"operations":[{"status":"Started"}]}`)
		case "GetInstance":
			fmt.Fprint(w, `{"instance":{"name":"server","arn":"arn:aws:lightsail:eu-west-1:123456789012:Instance/id","state":{"name":"running"},"publicIpAddress":"198.51.100.10","tags":[{"key":"microserver:provision","value":"owner"}]}}`)
		default:
			t.Errorf("unexpected AWS action %s", action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fixture", "fixture", ""),
	}}
	ctx := context.Background()
	const ref = "eu-west-1/server"
	if err := p.CreateLightsail(ctx, LightsailCreateRequest{
		Ref: ref, Zone: "eu-west-1a", Image: "debian_12", Plan: "nano", UserData: "launch script", Token: "owner",
	}); err != nil {
		t.Fatal(err)
	}
	if inst, err := p.OwnedLightsail(ctx, ref, "owner"); err != nil || !inst.Running() || inst.Ref != ref {
		t.Fatalf("owned instance = %#v, %v", inst, err)
	}
	if _, err := p.OwnedLightsail(ctx, ref, "other"); !errors.Is(err, ErrLightsailOwnership) {
		t.Fatalf("external instance: %v", err)
	}
}

func TestLightsailCreateExplainsAWSInstanceQuota(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		quota         bool
	}{
		{"zero quota", "Sorry, you've reached your maximum limit of Lightsail Instances : 0. If you're new to Lightsail, please try again later.", true},
		{"invalid plan", "Bundle not supported in this Availability Zone", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				w.Header().Set("X-Amzn-RequestId", "quota-request-fixture")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"__type":"InvalidInputException","message":%q}`, tc.message)
			}))
			defer server.Close()
			p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
				Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
				Credentials: credentials.NewStaticCredentialsProvider("fixture", "fixture", ""),
			}}
			err := p.CreateLightsail(context.Background(), LightsailCreateRequest{
				Ref: "us-east-1/server", Zone: "us-east-1a", Image: "debian_12", Plan: "nano", Token: "owner",
			})
			var invalid *types.InvalidInputException
			if !errors.As(err, &invalid) || invalid.ErrorMessage() != tc.message || !strings.Contains(err.Error(), "quota-request-fixture") {
				t.Fatalf("original AWS error or request ID lost: %v", err)
			}
			hasHint := strings.Contains(err.Error(), "سقف اعلام‌شده 0") && strings.Contains(err.Error(), "us-east-1")
			if hasHint != tc.quota {
				t.Fatalf("unexpected quota hint: %v", err)
			}
		})
	}
}
