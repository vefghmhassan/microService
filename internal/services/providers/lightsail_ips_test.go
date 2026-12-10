package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	lightsailtypes "github.com/aws/aws-sdk-go-v2/service/lightsail/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func TestLightsailStaticIPQuotaClassification(t *testing.T) {
	const details = "You have reached the maximum number of static IPs for your account."
	responseError := func(message string) error {
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      errors.New(message),
		}
	}
	_, operationErr := lightsailIPOperationResult(lightsailtypes.Operation{
		Status: lightsailtypes.OperationStatusFailed, ErrorDetails: aws.String(details),
	})
	for _, err := range []error{lightsailIPWriteError(responseError(details)), operationErr} {
		if !errors.Is(err, ErrLightsailStaticIPQuota) || !errors.Is(err, ErrLightsailIPRejected) {
			t.Fatalf("expected a definite quota rejection, got %v", err)
		}
	}
	if err := lightsailIPWriteError(responseError("Invalid Static IP name")); errors.Is(err, ErrLightsailStaticIPQuota) {
		t.Fatalf("unrelated rejection classified as quota: %v", err)
	}
}

func TestLightsailStaticIPAPIUsesIdentityAndRegion(t *testing.T) {
	const identity = "arn:aws:lightsail:eu-west-2:123456789012:Instance/id"
	const ipARN = "arn:aws:lightsail:eu-west-2:123456789012:StaticIp/id"
	const ref = "eu-west-2/server"
	var allocated, attached bool
	var writes []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-2/lightsail/aws4_request") {
			t.Error("selected region was not used for signing")
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, action, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		attachment := ""
		if attached {
			attachment = "server"
		}
		ip := fmt.Sprintf(`{"name":"managed","arn":%q,"ipAddress":"198.51.100.39","isAttached":%t,"attachedTo":%q}`, ipARN, attached, attachment)
		switch action {
		case "GetInstance":
			fmt.Fprintf(w, `{"instance":{"name":"server","arn":%q,"state":{"name":"running"},"publicIpAddress":"198.51.100.39","isStaticIp":%t}}`, identity, attached)
		case "GetStaticIp":
			if !allocated || input["staticIpName"] != "managed" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"__type":"NotFoundException","message":"missing fixture IP"}`)
				return
			}
			fmt.Fprintf(w, `{"staticIp":%s}`, ip)
		case "GetStaticIps":
			if input["pageToken"] == "" {
				fmt.Fprint(w, `{"staticIps":[],"nextPageToken":"second"}`)
				return
			}
			fmt.Fprintf(w, `{"staticIps":[%s]}`, ip)
		case "GetOperation":
			fmt.Fprintf(w, `{"operation":{"id":%q,"status":"Succeeded","isTerminal":true}}`, input["operationId"])
		case "AllocateStaticIp", "AttachStaticIp", "DetachStaticIp", "ReleaseStaticIp":
			if input["staticIpName"] != "managed" || (action == "AttachStaticIp" && input["instanceName"] != "server") {
				t.Errorf("%s used the wrong resource: %v", action, input)
			}
			writes = append(writes, action)
			switch action {
			case "AllocateStaticIp":
				allocated = true
			case "AttachStaticIp":
				attached = true
			case "DetachStaticIp":
				attached = false
			case "ReleaseStaticIp":
				allocated = false
			}
			fmt.Fprintf(w, `{"operations":[{"id":%q,"status":"Started"}]}`, action)
		default:
			t.Errorf("unexpected Lightsail API call %s", action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", ""),
	}}
	ctx := context.Background()
	ip := LightsailStaticIP{Name: "managed", ARN: ipARN}
	for _, action := range []LightsailIPAction{LightsailAllocateIP, LightsailAttachIP, LightsailDetachIP, LightsailReleaseIP} {
		ids, err := p.ChangeStaticIP(ctx, ref, identity, action, ip)
		if err != nil || len(ids) != 1 {
			t.Fatalf("%s: %v %v", action, ids, err)
		}
		if done, err := p.StaticIPOperation(ctx, ref, identity, ids[0]); err != nil || !done {
			t.Fatalf("operation %s: complete=%v err=%v", ids[0], done, err)
		}
		if action == LightsailAttachIP {
			if current, err := p.AttachedStaticIP(ctx, ref, identity); err != nil || current.ARN != ip.ARN || current.AttachedTo != "server" {
				t.Fatalf("attached IP: %+v %v", current, err)
			}
			if _, err := p.ChangeStaticIP(ctx, ref, identity, LightsailReleaseIP, ip); !errors.Is(err, ErrLightsailIPRejected) {
				t.Fatalf("release of attached IP: %v", err)
			}
		}
	}
	if _, err := p.GetStaticIP(ctx, ref, identity, ip.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("released IP: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"AllocateStaticIp", "AttachStaticIp", "DetachStaticIp", "ReleaseStaticIp"}; !slices.Equal(writes, want) {
		t.Fatalf("writes = %v, want %v", writes, want)
	}
}
