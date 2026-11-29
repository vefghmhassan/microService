package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestAWSProviderUsesTheExistingInstance(t *testing.T) {
	for _, typ := range []string{"aws_ec2", "aws_lightsail"} {
		t.Run(typ, func(t *testing.T) {
			name := "server"
			if typ == "aws_ec2" {
				name = "i-1234567890abcdef0"
			}
			state, ip := "running", "198.51.100.20"
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if typ == "aws_ec2" {
					if err := r.ParseForm(); err != nil {
						t.Error(err)
						return
					}
					switch action := r.FormValue("Action"); action {
					case "DescribeInstances":
						w.Header().Set("Content-Type", "text/xml")
						fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><ownerId>123456789012</ownerId><instancesSet><item><instanceId>%s</instanceId><instanceState><name>%s</name></instanceState><rootDeviceType>ebs</rootDeviceType><ipAddress>%s</ipAddress></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, name, state, ip)
					case "StopInstances", "StartInstances":
						if r.FormValue("InstanceId.1") != name {
							t.Errorf("wrong EC2 instance: %v", r.Form)
						}
						writes = append(writes, action)
						if action == "StopInstances" {
							state, ip = "stopped", ""
						} else {
							state, ip = "running", "198.51.100.21"
						}
						w.Header().Set("Content-Type", "text/xml")
						fmt.Fprintf(w, "<%[1]sResponse></%[1]sResponse>", action)
					default:
						t.Errorf("unexpected EC2 call: %s", action)
						w.WriteHeader(http.StatusBadRequest)
					}
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				_, action, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
				item := fmt.Sprintf(`{"name":%q,"arn":"arn:aws:lightsail:us-east-1:123456789012:Instance/id","state":{"name":%q},"publicIpAddress":%q,"isStaticIp":false}`, name, state, ip)
				switch action {
				case "GetInstances":
					fmt.Fprint(w, `{"instances":[`+item+`]}`)
				case "GetInstance":
					fmt.Fprint(w, `{"instance":`+item+`}`)
				case "StopInstance", "StartInstance":
					writes = append(writes, action)
					if action == "StopInstance" {
						state, ip = "stopped", ""
					} else {
						state, ip = "running", "198.51.100.21"
					}
					fmt.Fprint(w, `{"operations":[]}`)
				default:
					t.Errorf("unexpected Lightsail call: %s", action)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			p := &awsProvider{typ: typ, cfg: aws.Config{
				Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
				Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", ""),
			}}
			ctx := context.Background()
			instances, err := p.Existing(ctx, "us-east-1")
			if err != nil || len(instances) != 1 {
				t.Fatalf("existing = %+v, %v", instances, err)
			}
			original := instances[0]
			if err := p.Stop(ctx, original.Ref, "mismatched identity"); err == nil {
				t.Fatal("wrong identity was allowed")
			}
			if err := p.Stop(ctx, original.Ref, original.Identity); err != nil {
				t.Fatal(err)
			}
			if err := p.Start(ctx, original.Ref, original.Identity); err != nil {
				t.Fatal(err)
			}
			if err := p.Delete(ctx, original.Ref); !errors.Is(err, ErrAWSAttachOnly) {
				t.Fatalf("ordinary delete: %v", err)
			}
			if _, err := p.Create(ctx, CreateRequest{}); !errors.Is(err, ErrAWSAttachOnly) {
				t.Fatalf("ordinary create: %v", err)
			}
			current, err := p.Inspect(ctx, original.Ref)
			if err != nil || current.Identity != original.Identity || current.Ref != original.Ref || current.IPv4 == original.IPv4 {
				t.Fatalf("current = %+v, %v", current, err)
			}
			want := []string{"StopInstance", "StartInstance"}
			if typ == "aws_ec2" {
				want = []string{"StopInstances", "StartInstances"}
			}
			if !slices.Equal(writes, want) {
				t.Fatalf("writes %v, want %v", writes, want)
			}
		})
	}
}
