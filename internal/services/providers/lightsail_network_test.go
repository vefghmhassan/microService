package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestLightsailFirewallUsesRegionalAPIAndExplicitIPv4(t *testing.T) {
	const identity = "arn:aws:lightsail:eu-west-2:123456789012:Instance/id"
	const ref = "eu-west-2/server"
	var writes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			InstanceName string `json:"instanceName"`
			PortInfo     struct {
				FromPort  int
				ToPort    int
				Protocol  string
				Cidrs     []string
				IPv6Cidrs []string
			} `json:"portInfo"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-2/lightsail/aws4_request") || body.InstanceName != "server" {
			t.Errorf("incorrect target: %q, %q", r.Header.Get("Authorization"), body.InstanceName)
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, action, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		switch action {
		case "GetInstance":
			fmt.Fprintf(w, `{"instance":{"name":"server","arn":%q,"state":{"name":"stopped"}}}`, identity)
		case "GetInstancePortStates":
			fmt.Fprint(w, `{"portStates":[{"fromPort":8000,"toPort":8100,"protocol":"tcp","state":"open","cidrs":["192.0.2.0/24"],"ipv6Cidrs":["2001:db8::/32"]}]}`)
		case "OpenInstancePublicPorts":
			writes++
			p := body.PortInfo
			if p.FromPort != 8443 || p.ToPort != 8443 || p.Protocol != "tcp" ||
				!slices.Equal(p.Cidrs, []string{LightsailPublicIPv4}) || p.IPv6Cidrs == nil || len(p.IPv6Cidrs) != 0 {
				t.Errorf("unexpected IPv4-only rule: %+v", p)
			}
			fmt.Fprint(w, `{"operation":{"id":"ok","status":"Succeeded","isTerminal":true}}`)
		default:
			t.Errorf("unexpected AWS action %q", action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p := &awsProvider{typ: "aws_lightsail", cfg: aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("access", "secret", ""),
	}}
	ctx := context.Background()
	rules, err := p.FirewallRules(ctx, ref, identity)
	if err != nil || len(rules) != 1 || rules[0].FromPort != 8000 || rules[0].ToPort != 8100 ||
		!slices.Equal(rules[0].IPv4, []string{"192.0.2.0/24"}) || !slices.Equal(rules[0].IPv6, []string{"2001:db8::/32"}) {
		t.Fatalf("read returned %+v, %v", rules, err)
	}
	if err := p.OpenIPv4Port(ctx, ref, strings.Replace(identity, "Instance/id", "Instance/another", 1), "tcp", 8443); err == nil {
		t.Fatal("expected mismatch to reject write")
	}
	if err := p.OpenIPv4Port(ctx, ref, identity, "tcp", 8443); err != nil || writes != 1 {
		t.Fatalf("writes = %d, err = %v", writes, err)
	}
}
