package providers

import (
	"context"
	"encoding/base64"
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
			const fingerprint = "SHA256:kpEa+rw/Uq3zxaYZN8KT501iBtJOIdHG52dFi66EEfQ"
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if typ == "aws_ec2" {
					if err := r.ParseForm(); err != nil {
						t.Error(err)
						return
					}
					switch action := r.FormValue("Action"); action {
					case "GetConsoleOutput":
						if r.FormValue("InstanceId") != name {
							t.Error("console output requested for the wrong EC2 instance")
						}
						output := "outside SSH block SHA256:L8l6pepcA7iqW/jBecQjVZClUrKY+o2cHLI0iHerbVc\n" +
							"ec2: -----BEGIN SSH HOST KEY FINGERPRINTS-----\nec2: 256 " + fingerprint + " (ED25519)\n" +
							"ec2: -----END SSH HOST KEY FINGERPRINTS-----"
						fmt.Fprintf(w, "<GetConsoleOutputResponse><instanceId>%s</instanceId><output>%s</output></GetConsoleOutputResponse>", name, base64.StdEncoding.EncodeToString([]byte(output)))
					case "DescribeInstances":
						w.Header().Set("Content-Type", "text/xml")
						fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><ownerId>123456789012</ownerId><instancesSet><item><instanceId>%s</instanceId><instanceState><name>%s</name></instanceState><rootDeviceType>ebs</rootDeviceType><ipAddress>%s</ipAddress></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, name, state, ip)
					case "StopInstances", "StartInstances", "TerminateInstances":
						if r.FormValue("InstanceId.1") != name {
							t.Errorf("wrong EC2 instance: %v", r.Form)
						}
						writes = append(writes, action)
						switch action {
						case "StopInstances":
							state, ip = "stopped", ""
						case "StartInstances":
							state, ip = "running", "198.51.100.21"
						case "TerminateInstances":
							state, ip = "terminated", ""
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
				case "GetInstanceAccessDetails":
					fmt.Fprintf(w, `{"accessDetails":{"instanceName":%q,"hostKeys":[{"fingerprintSHA256":%q}]}}`, name, fingerprint)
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
			pins, err := p.HostFingerprints(ctx, original.Ref)
			if err != nil || !slices.Equal(pins, []string{fingerprint}) {
				t.Fatalf("AWS host fingerprints = %v, %v", pins, err)
			}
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
				if err := p.Purge(ctx, current.Ref, "mismatched identity"); err == nil {
					t.Fatal("wrong identity was allowed for EC2 termination")
				}
				if err := p.Purge(ctx, current.Ref, current.Identity); err != nil {
					t.Fatal(err)
				}
				want = []string{"StopInstances", "StartInstances", "TerminateInstances"}
			}
			if !slices.Equal(writes, want) {
				t.Fatalf("writes %v, want %v", writes, want)
			}
		})
	}
}

func TestEC2QueryUsesSignedPaginationAndInstanceErrors(t *testing.T) {
	var pages []string
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		if r.Method != http.MethodPost || r.FormValue("Version") != ec2APIVersion ||
			!strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=fake/") ||
			!strings.Contains(auth, "/eu-west-1/ec2/aws4_request") ||
			r.Header.Get("X-Amz-Security-Token") != "fixture-session" {
			t.Error("EC2 Query request was not signed for the selected region and session")
		}
		w.Header().Set("Content-Type", "text/xml")
		switch r.FormValue("Action") {
		case "DescribeRegions":
			fmt.Fprint(w, `<DescribeRegionsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><regionInfo><item><regionName>eu-west-1</regionName></item></regionInfo></DescribeRegionsResponse>`)
		case "DescribeInstances":
			if id := r.FormValue("InstanceId.1"); id != "" {
				if r.FormValue("MaxResults") != "" {
					t.Error("EC2 forbids pagination size on an instance ID lookup")
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `<Response><Errors><Error><Code>InvalidInstanceID.NotFound</Code><Message>gone</Message></Error></Errors></Response>`)
				return
			}
			if r.FormValue("MaxResults") != "100" {
				t.Error("expected paginated inventory")
			}
			token := r.FormValue("NextToken")
			pages = append(pages, token)
			if token == "" {
				fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet><item><ownerId>123456789012</ownerId><instancesSet><item><instanceId>i-first</instanceId><instanceState><name>running</name></instanceState><ipAddress>198.51.100.20</ipAddress><rootDeviceType>ebs</rootDeviceType><tagSet><item><key>Name</key><value>database</value></item></tagSet><networkInterfaceSet><item><association><ipOwnerId>amazon</ipOwnerId></association></item></networkInterfaceSet></item></instancesSet></item></reservationSet><nextToken>p2+=/</nextToken></DescribeInstancesResponse>`)
			} else {
				fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet><item><ownerId>123456789012</ownerId><instancesSet><item><instanceId>i-second</instanceId><instanceState><name>running</name></instanceState><ipAddress>198.51.100.21</ipAddress><rootDeviceType>ebs</rootDeviceType><networkInterfaceSet><item><privateIpAddressesSet><item><association><ipOwnerId>123456789012</ipOwnerId></association></item></privateIpAddressesSet></item></networkInterfaceSet></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`)
			}
		default:
			t.Error("unexpected action")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	p := &awsProvider{typ: "aws_ec2", cfg: aws.Config{
		Region: "eu-west-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fake", "fake", "fixture-session"),
	}}
	ctx := context.Background()
	regions, err := p.Regions(ctx)
	if err != nil || len(regions) != 1 || regions[0].ID != "eu-west-1" {
		t.Fatalf("regions = %v, %v", regions, err)
	}
	instances, err := p.Existing(ctx, "eu-west-1")
	if err != nil || len(instances) != 2 {
		t.Fatalf("instances = %v, %v", instances, err)
	}
	if !slices.Equal(pages, []string{"", "p2+=/"}) || instances[0].Name != "database" ||
		instances[0].Identity != "arn:aws:ec2:eu-west-1:123456789012:instance/i-first" ||
		instances[0].Issue != "" || instances[1].Issue != "Elastic IP is attached" {
		t.Fatalf("pages = %v, instances = %+v", pages, instances)
	}
	if _, err := p.Inspect(ctx, "eu-west-1/i-gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing EC2 instance = %v", err)
	}
}
