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
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestLightsailIPInventoryPagination(t *testing.T) {
	const owner = "arn:aws:lightsail:eu-west-2:123456789012:"
	var pages atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Amz-Target") != "Lightsail_20161128.GetStaticIps" ||
			!strings.Contains(r.Header.Get("Authorization"), "/eu-west-2/lightsail/aws4_request") {
			t.Errorf("incorrect target or region: %s", r.Header.Get("X-Amz-Target"))
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch input["pageToken"] {
		case "":
			fmt.Fprintf(w, `{"staticIps":[{"name":"old","arn":"%sStaticIp/old","ipAddress":"198.51.100.40","isAttached":false}],"nextPageToken":"two"}`, owner)
		case "two":
			fmt.Fprintf(w, `{"staticIps":[{"name":"current","arn":"%sStaticIp/current","ipAddress":"198.51.100.41","isAttached":true,"attachedTo":"first"}]}`, owner)
		default:
			t.Errorf("unexpected page token: %v", input)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer api.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(api.URL), HTTPClient: api.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", ""),
	}}
	ips, err := p.ListStaticIPs(context.Background(), "eu-west-2/first", owner+"Instance/immutable")
	if err != nil || len(ips) != 2 || ips[0].Name != "old" || ips[0].AttachedTo != "" || ips[1].AttachedTo != "first" || pages.Load() != 2 {
		t.Fatalf("pages=%d, IPs=%+v: %v", pages.Load(), ips, err)
	}
}

func TestLightsailReleaseRequestIsNeverRetriedBySDK(t *testing.T) {
	const owner = "arn:aws:lightsail:eu-west-2:123456789012:"
	ip := LightsailStaticIP{Name: "old", ARN: owner + "StaticIp/old", Address: "198.51.100.40"}
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "Lightsail_20161128.GetStaticIp":
			fmt.Fprintf(w, `{"staticIp":{"name":%q,"arn":%q,"ipAddress":%q,"isAttached":false}}`, ip.Name, ip.ARN, ip.Address)
		case "Lightsail_20161128.ReleaseStaticIp":
			writes.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		default:
			t.Errorf("unexpected call: %s", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer api.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "eu-west-2", BaseEndpoint: aws.String(api.URL), HTTPClient: api.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", ""),
		Retryer:     func() aws.Retryer { return retry.NewStandard() },
	}}
	ids, err := p.ChangeStaticIP(context.Background(), "eu-west-2/first", owner+"Instance/immutable", LightsailReleaseIP, ip)
	if err == nil || errors.Is(err, ErrLightsailIPRejected) || len(ids) != 0 || writes.Load() != 1 {
		t.Fatalf("release writes=%d, operation IDs=%v, error=%v", writes.Load(), ids, err)
	}
}

func TestEC2ElasticIPInventoryUsesVerifiedInstanceInterfaces(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-2/ec2/aws4_request") {
			t.Error("selected EC2 region was not used for signing")
		}
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			if r.Form.Get("InstanceId.1") != "i-first" {
				t.Errorf("incorrect instance lookup: %v", r.Form)
			}
			fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet><item><ownerId>123456789012</ownerId><instancesSet><item>
<instanceId>i-first</instanceId><instanceState><name>running</name></instanceState><ipAddress>198.51.100.41</ipAddress>
<networkInterfaceSet><item><networkInterfaceId>eni-first</networkInterfaceId></item></networkInterfaceSet>
</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`)
		case "DescribeAddresses":
			fmt.Fprint(w, `<DescribeAddressesResponse><addressesSet>
<item><allocationId>eipalloc-free</allocationId><publicIp>198.51.100.40</publicIp></item>
<item><allocationId>eipalloc-ours</allocationId><publicIp>198.51.100.41</publicIp><networkInterfaceId>eni-first</networkInterfaceId></item>
<item><allocationId>eipalloc-other</allocationId><publicIp>198.51.100.42</publicIp><associationId>eipassoc-other</associationId></item>
<item><allocationId>eipalloc-carrier</allocationId><carrierIp>198.51.100.43</carrierIp></item>
</addressesSet></DescribeAddressesResponse>`)
		default:
			t.Errorf("unexpected EC2 action: %s", r.Form.Get("Action"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer api.Close()
	p := &awsProvider{typ: "aws_ec2", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(api.URL), HTTPClient: api.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", ""),
	}}
	instance, err := p.Inspect(context.Background(), "eu-west-2/i-first")
	if err != nil {
		t.Fatal(err)
	}
	ips, err := p.ListElasticAddresses(context.Background(), instance)
	want := []EC2ElasticAddress{
		{AllocationID: "eipalloc-free", Address: "198.51.100.40"},
		{AllocationID: "eipalloc-ours", Address: "198.51.100.41", Associated: true, OnInstance: true},
		{AllocationID: "eipalloc-other", Address: "198.51.100.42", Associated: true},
	}
	if err != nil || !reflect.DeepEqual(ips, want) || calls.Load() != 2 {
		t.Fatalf("calls=%d, IPs=%+v: %v", calls.Load(), ips, err)
	}
}
