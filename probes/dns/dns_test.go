// Copyright 2017-2024 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dns

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cloudprober/cloudprober/internal/validators"
	dnsvalidatorpb "github.com/cloudprober/cloudprober/internal/validators/dns/proto"
	validatorpb "github.com/cloudprober/cloudprober/internal/validators/proto"
	"github.com/cloudprober/cloudprober/logger"
	"github.com/cloudprober/cloudprober/probes/common/sched"
	configpb "github.com/cloudprober/cloudprober/probes/dns/proto"
	"github.com/cloudprober/cloudprober/probes/options"
	"github.com/cloudprober/cloudprober/targets"
	"github.com/cloudprober/cloudprober/targets/endpoint"
	"github.com/miekg/dns"
	"google.golang.org/protobuf/proto"
)

// If question contains a bad domain or type, DNS query response status should
// contain an error.
const (
	questionBadDomain    = "nosuchname"
	questionBadType      = configpb.QueryType_CAA
	answerContent        = " 3600 IN A 192.168.0.1"
	answerMatchPattern   = "3600"
	answerNoMatchPattern = "NAA"
)

var (
	globalLog = logger.Logger{}
)

type mockClient struct {
	authoritative bool
	serverName    string

	// mu protects lastMsg, which is written by all the requests of a probe
	// run, and those can run concurrently (requests_per_probe > 1).
	mu      sync.Mutex
	lastMsg *dns.Msg
}

func (c *mockClient) getLastMsg() *dns.Msg {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastMsg
}

// Exchange implementation that returns an error status if the query is for
// questionBad[Domain|Type]. This allows us to check if query parameters are
// populated correctly.
func (c *mockClient) ExchangeContext(ctx context.Context, in *dns.Msg, fullTarget string) (*dns.Msg, time.Duration, error) {
	c.mu.Lock()
	c.lastMsg = in
	c.mu.Unlock()

	if fullTarget != "8.8.8.8:53" {
		return nil, 0, fmt.Errorf("unexpected target: %v", fullTarget)
	}
	out := &dns.Msg{MsgHdr: dns.MsgHdr{Authoritative: c.authoritative}}
	question := in.Question[0]
	if question.Name == questionBadDomain+"." || int(question.Qtype) == int(questionBadType) {
		out.Rcode = dns.RcodeNameError
	}
	answerStr := question.Name + answerContent
	a, err := dns.NewRR(answerStr)
	if err != nil {
		globalLog.Errorf("Error parsing answer \"%s\": %v", answerStr, err)
	} else {
		out.Answer = []dns.RR{a}
	}
	return out, time.Millisecond, nil
}
func (*mockClient) setTimeout(time.Duration)           {}
func (*mockClient) setSourceIP(net.IP)                 {}
func (*mockClient) setDNSProto(configpb.DNSProto, int) {}
func (c *mockClient) withServerName(name string) Client {
	c.serverName = name
	return c
}

func runProbeAndVerify(t *testing.T, testName string, p *Probe, total, success int64) {
	p.client = new(mockClient)
	p.targets = p.opts.Targets.ListEndpoints()

	for _, target := range p.targets {
		runReq := &sched.RunProbeForTargetRequest{Target: target}
		p.runProbe(context.Background(), runReq)

		result := runReq.Result.(*probeRunResult)
		if result.total.Int64() != total || result.success.Int64() != success {
			t.Errorf("test(%s): result mismatch got (total, success) = (%d, %d), want (%d, %d)",
				testName, result.total.Int64(), result.success.Int64(), total, success)
		}
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		description string
		probeConf   *configpb.ProbeConf
		wantTotal   int64
		wantSuccess int64
		wantErr     bool
	}{
		{
			description: "basic",
			probeConf:   &configpb.ProbeConf{},
			wantTotal:   1,
			wantSuccess: 1,
		},
		{
			description: "error_in_config",
			probeConf: &configpb.ProbeConf{
				RequestsPerProbe:     proto.Int32(21),
				RequestsIntervalMsec: proto.Int32(100),
			},
			wantErr: true,
		},
		{
			description: "req_per_probe",
			probeConf: &configpb.ProbeConf{
				RequestsPerProbe: proto.Int32(2),
			},
			wantTotal:   2,
			wantSuccess: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			p := &Probe{}
			opts := &options.Options{
				Targets:   targets.StaticTargets("8.8.8.8"),
				Interval:  2 * time.Second,
				Timeout:   time.Second,
				ProbeConf: test.probeConf,
			}
			err := p.Init("dns_test", opts)
			if (err != nil) != test.wantErr {
				t.Errorf("got err: %v, want err: %v", err, test.wantErr)
			}
			if err != nil {
				return
			}
			runProbeAndVerify(t, "basic", p, test.wantTotal, test.wantSuccess)
		})
	}
}

type testTargets struct {
	Name       string
	IP         net.IP
	Labels     map[string]string
	resolvedIP net.IP
}

func (tt *testTargets) ListEndpoints() []endpoint.Endpoint {
	return []endpoint.Endpoint{{Name: tt.Name, IP: tt.IP, Labels: tt.Labels}}
}

func (tt *testTargets) Resolve(string, int) (net.IP, error) {
	return tt.resolvedIP, nil
}

func TestResolveFirst(t *testing.T) {
	p := &Probe{}
	opts := options.DefaultOptions()

	tt := &testTargets{Name: "foo", IP: net.ParseIP("8.8.8.8")}
	opts.Targets = tt
	opts.ProbeConf = &configpb.ProbeConf{ResolveFirst: proto.Bool(true)}
	if err := p.Init("dns_test_resolve_first", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}

	t.Run("success", func(t *testing.T) {
		runProbeAndVerify(t, "resolve_first_success", p, 1, 1)
	})

	tt.IP = nil
	t.Run("error", func(t *testing.T) {
		runProbeAndVerify(t, "resolve_first_error", p, 1, 0)
	})
}

func TestHostLabel(t *testing.T) {
	p := &Probe{}
	opts := options.DefaultOptions()

	// Mock client only answers queries to 8.8.8.8:53.
	tt := &testTargets{Name: "foo"}
	opts.Targets = tt
	opts.ProbeConf = &configpb.ProbeConf{}
	if err := p.Init("dns_test_host_label", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}

	t.Run("no_label", func(t *testing.T) {
		runProbeAndVerify(t, "host_label_none", p, 1, 0)
	})

	tt.Labels = map[string]string{endpoint.HostLabel: "8.8.8.8"}
	t.Run("label", func(t *testing.T) {
		runProbeAndVerify(t, "host_label", p, 1, 1)
	})
}

func TestProbeType(t *testing.T) {
	p := &Probe{}
	badType := questionBadType
	opts := &options.Options{
		Targets:  targets.StaticTargets("8.8.8.8"),
		Interval: 2 * time.Second,
		Timeout:  time.Second,
		ProbeConf: &configpb.ProbeConf{
			QueryType: &badType,
		},
	}
	if err := p.Init("dns_probe_type_test", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}
	runProbeAndVerify(t, "probetype", p, 1, 0)
}

func TestProbeProto(t *testing.T) {
	tests := []struct {
		name      string
		dnsProto  *configpb.DNSProto
		ipVersion int
		wantNet   string
	}{
		{name: "default", wantNet: "udp"},
		{name: "udp", dnsProto: configpb.DNSProto_UDP.Enum(), wantNet: "udp"},
		{name: "udp_ipv4", dnsProto: configpb.DNSProto_UDP.Enum(), ipVersion: 4, wantNet: "udp4"},
		{name: "udp_ipv6", dnsProto: configpb.DNSProto_UDP.Enum(), ipVersion: 6, wantNet: "udp6"},
		{name: "tcp", dnsProto: configpb.DNSProto_TCP.Enum(), wantNet: "tcp"},
		{name: "tcp_ipv4", dnsProto: configpb.DNSProto_TCP.Enum(), ipVersion: 4, wantNet: "tcp4"},
		{name: "tcp_ipv6", dnsProto: configpb.DNSProto_TCP.Enum(), ipVersion: 6, wantNet: "tcp6"},
		{name: "tcp_tls", dnsProto: configpb.DNSProto_TCP_TLS.Enum(), wantNet: "tcp-tls"},
		{name: "tcp_tls_ipv4", dnsProto: configpb.DNSProto_TCP_TLS.Enum(), ipVersion: 4, wantNet: "tcp4-tls"},
		{name: "tcp_tls_ipv6", dnsProto: configpb.DNSProto_TCP_TLS.Enum(), ipVersion: 6, wantNet: "tcp6-tls"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			p := &Probe{}
			opts := &options.Options{
				Targets:   targets.StaticTargets("8.8.8.8"),
				Interval:  2 * time.Second,
				Timeout:   time.Second,
				IPVersion: test.ipVersion,
				ProbeConf: &configpb.ProbeConf{
					DnsProto: test.dnsProto,
				},
			}
			if err := p.Init("dns_probe_proto_test", opts); err != nil {
				t.Fatalf("Error creating probe: %v", err)
			}
			gotNet := p.client.(*clientImpl).Net
			if gotNet != test.wantNet {
				t.Errorf("client.Net = %q, want %q", gotNet, test.wantNet)
			}
		})
	}
}

func TestClientWithServerName(t *testing.T) {
	tests := []struct {
		name           string
		serverName     string
		wantServerName string
		wantSameClient bool
	}{
		{
			name:           "hostname",
			serverName:     "dns.example.com",
			wantServerName: "dns.example.com",
		},
		{
			name:           "ipv4_literal",
			serverName:     "8.8.8.8",
			wantSameClient: true,
		},
		{
			name:           "ipv6_literal",
			serverName:     "2001:4860:4860::8888",
			wantSameClient: true,
		},
		{
			name:           "empty_server_name",
			serverName:     "",
			wantSameClient: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orig := &clientImpl{}
			got := orig.withServerName(test.serverName).(*clientImpl)
			if (got == orig) != test.wantSameClient {
				t.Errorf("got same client = %v, want %v", got == orig, test.wantSameClient)
			}
			if test.wantServerName == "" {
				if got.TLSConfig != nil {
					t.Errorf("got.TLSConfig = %v, want nil", got.TLSConfig)
				}
				return
			}
			if got.TLSConfig == nil {
				t.Fatal("got.TLSConfig = nil, want non-nil")
			}
			if got.TLSConfig.ServerName != test.wantServerName {
				t.Errorf("got.TLSConfig.ServerName = %q, want %q", got.TLSConfig.ServerName, test.wantServerName)
			}
			if orig.TLSConfig != nil {
				t.Errorf("orig.TLSConfig mutated to %v, want nil", orig.TLSConfig)
			}
		})
	}
}

func TestTCPTLSServerName(t *testing.T) {
	// Mock client only answers queries to 8.8.8.8:53.
	tests := []struct {
		name           string
		dnsProto       configpb.DNSProto
		resolveFirst   *bool
		target         endpoint.Endpoint
		resolvedIP     net.IP
		wantSuccess    int64
		wantServerName string
	}{
		{
			name:           "tcp_tls_resolve_first_hostname",
			dnsProto:       configpb.DNSProto_TCP_TLS,
			resolveFirst:   proto.Bool(true),
			target:         endpoint.Endpoint{Name: "dns.example.com"},
			resolvedIP:     net.ParseIP("8.8.8.8"),
			wantSuccess:    1,
			wantServerName: "dns.example.com",
		},
		{
			name:     "tcp_tls_default_resolve_first_with_ip",
			dnsProto: configpb.DNSProto_TCP_TLS,
			target: endpoint.Endpoint{
				Name: "dns.example.com",
				IP:   net.ParseIP("8.8.8.8"),
			},
			wantSuccess:    1,
			wantServerName: "dns.example.com",
		},
		{
			name:         "tcp_tls_host_label",
			dnsProto:     configpb.DNSProto_TCP_TLS,
			resolveFirst: proto.Bool(true),
			target: endpoint.Endpoint{
				Name:   "alias",
				IP:     net.ParseIP("8.8.8.8"),
				Labels: map[string]string{endpoint.HostLabel: "dot.example.com"},
			},
			wantSuccess:    1,
			wantServerName: "dot.example.com",
		},
		{
			name:         "tcp_tls_resolve_first_false",
			dnsProto:     configpb.DNSProto_TCP_TLS,
			resolveFirst: proto.Bool(false),
			target: endpoint.Endpoint{
				Name: "dns.example.com",
				IP:   net.ParseIP("8.8.8.8"),
			},
			wantSuccess:    0,
			wantServerName: "",
		},
		{
			name:         "udp_resolve_first",
			dnsProto:     configpb.DNSProto_UDP,
			resolveFirst: proto.Bool(true),
			target: endpoint.Endpoint{
				Name: "dns.example.com",
				IP:   net.ParseIP("8.8.8.8"),
			},
			wantSuccess:    1,
			wantServerName: "",
		},
		{
			name:     "tcp_tls_connect_to",
			dnsProto: configpb.DNSProto_TCP_TLS,
			target: endpoint.Endpoint{
				Name:      "dns.example.com",
				ConnectTo: "8.8.8.8",
			},
			wantSuccess:    1,
			wantServerName: "dns.example.com",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			p := &Probe{}
			opts := options.DefaultOptions()
			opts.Targets = &testTargets{resolvedIP: test.resolvedIP}
			opts.ProbeConf = &configpb.ProbeConf{
				DnsProto:     test.dnsProto.Enum(),
				ResolveFirst: test.resolveFirst,
			}
			if err := p.Init("dns_tls_server_name_test", opts); err != nil {
				t.Fatalf("Error creating probe: %v", err)
			}

			mc := new(mockClient)
			p.client = mc
			runReq := &sched.RunProbeForTargetRequest{Target: test.target}
			p.runProbe(context.Background(), runReq)

			result := runReq.Result.(*probeRunResult)
			if got := result.success.Int64(); got != test.wantSuccess {
				t.Errorf("success = %d, want %d", got, test.wantSuccess)
			}
			if mc.serverName != test.wantServerName {
				t.Errorf("serverName = %q, want %q", mc.serverName, test.wantServerName)
			}
		})
	}
}

func TestBadName(t *testing.T) {
	p := &Probe{}
	opts := &options.Options{
		Targets:  targets.StaticTargets("8.8.8.8"),
		Interval: 2 * time.Second,
		Timeout:  time.Second,
		ProbeConf: &configpb.ProbeConf{
			ResolvedDomain: proto.String(questionBadDomain),
		},
	}
	if err := p.Init("dns_bad_domain_test", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}
	runProbeAndVerify(t, "baddomain", p, 1, 0)
}

func TestAnswerCheck(t *testing.T) {
	p := &Probe{}
	opts := &options.Options{
		Targets:  targets.StaticTargets("8.8.8.8"),
		Interval: 2 * time.Second,
		Timeout:  time.Second,
		ProbeConf: &configpb.ProbeConf{
			MinAnswers: proto.Uint32(1),
		},
	}
	if err := p.Init("dns_probe_answer_check_test", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}
	// expect success minAnswers == num answers returned == 1.
	runProbeAndVerify(t, "matchminanswers", p, 1, 1)

	opts.ProbeConf = &configpb.ProbeConf{
		MinAnswers: proto.Uint32(2),
	}
	if err := p.Init("dns_probe_answer_check_test", opts); err != nil {
		t.Fatalf("Error creating probe: %v", err)
	}
	// expect failure because only one answer returned and two wanted.
	runProbeAndVerify(t, "toofewanswers", p, 1, 0)
}

func TestRecursionDesired(t *testing.T) {
	for _, test := range []struct {
		description string
		probeConf   *configpb.ProbeConf
		want        bool
	}{
		{"default", &configpb.ProbeConf{}, true},
		{"enabled", &configpb.ProbeConf{RecursionDesired: proto.Bool(true)}, true},
		{"disabled", &configpb.ProbeConf{RecursionDesired: proto.Bool(false)}, false},
	} {
		t.Run(test.description, func(t *testing.T) {
			p := &Probe{}
			opts := &options.Options{
				Targets:   targets.StaticTargets("8.8.8.8"),
				Interval:  2 * time.Second,
				Timeout:   time.Second,
				ProbeConf: test.probeConf,
			}
			if err := p.Init("dns_recursion_desired_test", opts); err != nil {
				t.Fatalf("Error creating probe: %v", err)
			}

			client := new(mockClient)
			p.client = client
			p.targets = p.opts.Targets.ListEndpoints()
			p.runProbe(context.Background(), &sched.RunProbeForTargetRequest{Target: p.targets[0]})

			if client.getLastMsg() == nil {
				t.Fatal("no DNS query was sent")
			}
			if got := client.getLastMsg().RecursionDesired; got != test.want {
				t.Errorf("got recursion desired: %v, want: %v", got, test.want)
			}
		})
	}
}

// Verify that DNS probe passes the DNS response to the validators, so that
// DNS validator can look at the response header.
func TestDNSValidator(t *testing.T) {
	for _, test := range []struct {
		description   string
		authoritative bool
		wantSuccess   int64
	}{
		{"authoritative_response", true, 1},
		{"non_authoritative_response", false, 0},
	} {
		t.Run(test.description, func(t *testing.T) {
			valPb := []*validatorpb.Validator{
				{
					Name: "authoritative",
					Type: &validatorpb.Validator_DnsValidator{
						DnsValidator: &dnsvalidatorpb.Validator{Authoritative: proto.Bool(true)},
					},
				},
			}
			validator, err := validators.Init(valPb)
			if err != nil {
				t.Fatalf("Error initializing validators: %v", err)
			}

			p := &Probe{}
			opts := &options.Options{
				Targets:    targets.StaticTargets("8.8.8.8"),
				Interval:   2 * time.Second,
				Timeout:    time.Second,
				ProbeConf:  &configpb.ProbeConf{},
				Validators: validator,
			}
			if err := p.Init("dns_validator_test", opts); err != nil {
				t.Fatalf("Error creating probe: %v", err)
			}

			p.client = &mockClient{authoritative: test.authoritative}
			p.targets = p.opts.Targets.ListEndpoints()
			runReq := &sched.RunProbeForTargetRequest{Target: p.targets[0]}
			p.runProbe(context.Background(), runReq)

			result := runReq.Result.(*probeRunResult)
			if result.success.Int64() != test.wantSuccess {
				t.Errorf("got success: %d, want: %d", result.success.Int64(), test.wantSuccess)
			}
		})
	}
}

func TestValidator(t *testing.T) {
	p := &Probe{}
	for _, tst := range []struct {
		name      string
		pattern   string
		successCt int64
	}{
		{"match", answerMatchPattern, 1},
		{"nomatch", answerNoMatchPattern, 0},
	} {
		valPb := []*validatorpb.Validator{
			{
				Name: tst.name,
				Type: &validatorpb.Validator_Regex{Regex: tst.pattern},
			},
		}
		validator, err := validators.Init(valPb)
		if err != nil {
			t.Fatalf("Error initializing validator for pattern %v: %v", tst.pattern, err)
		}
		opts := &options.Options{
			Targets:    targets.StaticTargets("8.8.8.8"),
			Interval:   2 * time.Second,
			Timeout:    time.Second,
			ProbeConf:  &configpb.ProbeConf{},
			Validators: validator,
		}
		if err := p.Init("dns_probe_answer_"+tst.name, opts); err != nil {
			t.Fatalf("Error creating probe: %v", err)
		}
		runProbeAndVerify(t, tst.name, p, 1, tst.successCt)
	}
}
