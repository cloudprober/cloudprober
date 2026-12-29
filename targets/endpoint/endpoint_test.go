// Copyright 2019 The Cloudprober Authors.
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

package endpoint

import (
	"fmt"
	"net"
	"testing"
	"time"

	endpointpb "github.com/cloudprober/cloudprober/targets/endpoint/proto"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
)

func TestEndpointsFromNames(t *testing.T) {
	names := []string{"targetA", "targetB", "targetC"}
	endpoints := EndpointsFromNames(names)

	for i := range names {
		ep := endpoints[i]

		if ep.Name != names[i] {
			t.Errorf("Endpoint.Name=%s, want=%s", ep.Name, names[i])
		}
		if ep.Port != 0 {
			t.Errorf("Endpoint.Port=%d, want=0", ep.Port)
		}
		if len(ep.Labels) != 0 {
			t.Errorf("Endpoint.Labels=%v, want={}", ep.Labels)
		}
	}
}

func TestKey(t *testing.T) {
	for _, test := range []struct {
		name         string
		port         int
		labels       map[string]string
		ip           net.IP
		connectTo    string
		ignoreLabels []string
		key          string
	}{
		{
			name: "t1",
			port: 80,
			ip:   net.ParseIP("10.0.0.1"),
			key:  "t1_10.0.0.1_80",
		},
		{
			name:   "t1",
			port:   80,
			ip:     net.ParseIP("1234:5678::72"),
			labels: map[string]string{"app": "cloudprober", "dc": "xx"},
			key:    "t1_1234:5678::72_80_app:cloudprober_dc:xx",
		},
		{
			name:         "t1",
			port:         80,
			ip:           net.ParseIP("1234:5678::72"),
			labels:       map[string]string{"app": "cloudprober", "dc": "xx"},
			ignoreLabels: []string{"dc"},
			key:          "t1_1234:5678::72_80_app:cloudprober",
		},
		{
			name:   "t1",
			port:   80,
			labels: map[string]string{"dc": "xx", "app": "cloudprober"},
			key:    "t1__80_app:cloudprober_dc:xx",
		},
		{
			name:      "t1",
			port:      443,
			connectTo: "origin.internal",
			key:       "t1_origin.internal_443",
		},
	} {
		ep := Endpoint{
			Name:      test.name,
			Port:      test.port,
			IP:        test.ip,
			ConnectTo: test.connectTo,
			Labels:    test.labels,
		}
		t.Run(fmt.Sprintf("%v", ep), func(t *testing.T) {
			var opts []KeyOption
			if test.ignoreLabels != nil {
				opts = append(opts, WithIgnoreLabels(test.ignoreLabels...))
			}
			key := ep.Key(opts...)
			if key != test.key {
				t.Errorf("Got key: %s, want: %s", key, test.key)
			}
		})
	}
}

func TestEndpointHost(t *testing.T) {
	assert.Equal(t, "ep-1", (&Endpoint{Name: "ep-1"}).Host())
	assert.Equal(t, "ep-1", (&Endpoint{Name: "ep-1", Labels: map[string]string{HostLabel: ""}}).Host())
	assert.Equal(t, "lb.example.com", (&Endpoint{Name: "ep-1", Labels: map[string]string{HostLabel: "lb.example.com"}}).Host())
}

func TestEndpointConnectHost(t *testing.T) {
	assert.Equal(t, "ep-1", (&Endpoint{Name: "ep-1"}).ConnectHost())
	assert.Equal(t, "lb.example.com", (&Endpoint{Name: "ep-1", Labels: map[string]string{HostLabel: "lb.example.com"}}).ConnectHost())
	assert.Equal(t, "origin.internal", (&Endpoint{Name: "ep-1", ConnectTo: "origin.internal"}).ConnectHost())
	assert.Equal(t, "origin.internal", (&Endpoint{Name: "ep-1", Labels: map[string]string{HostLabel: "lb.example.com"}, ConnectTo: "origin.internal"}).ConnectHost())
}

func TestEndpointDst(t *testing.T) {
	tests := []struct {
		ep   Endpoint
		want string
	}{
		{
			ep: Endpoint{
				Name: "ep-1",
			},
			want: "ep-1",
		},
		{
			ep: Endpoint{
				Name: "ep-2",
				Port: 9313,
			},
			want: "ep-2:9313",
		},
	}
	for _, tt := range tests {
		t.Run(tt.ep.Key(), func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ep.Dst(), "destination")
		})
	}
}

func TestParseURL(t *testing.T) {
	type parts struct {
		scheme, host, path string
		port               int
	}
	tests := []struct {
		name      string
		s         string
		wantParts parts
		wantErr   bool
	}{
		{
			s:         "http://host:8080/path",
			wantParts: parts{scheme: "http", host: "host", path: "/path", port: 8080},
		},
		{
			s:         "https://host:8080",
			wantParts: parts{scheme: "https", host: "host", path: "/", port: 8080},
		},
		{
			s:         "http://host/path?query=1",
			wantParts: parts{scheme: "http", host: "host", path: "/path?query=1", port: 0},
		},
		{
			s:         "http://[abcf::0000]/path?query=1",
			wantParts: parts{scheme: "http", host: "abcf::0000", path: "/path?query=1", port: 0},
		},
		{
			s:         "http://[abcf::0000]:8080/path?query=1",
			wantParts: parts{scheme: "http", host: "abcf::0000", path: "/path?query=1", port: 8080},
		},
		{
			s:         "http://[abcf::0000]:8080/path?query=1",
			wantParts: parts{scheme: "http", host: "abcf::0000", path: "/path?query=1", port: 8080},
		},
		{
			s:       "http://[abcf::0000/path?query=1",
			wantErr: true,
		},
		{
			s:       "http://[abcf::0000]:asd/path?query=1",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.s, func(t *testing.T) {
			gotScheme, gotHost, gotPath, gotPort, err := parseURL(tt.s)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseURL() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				return
			}
			assert.Equal(t, tt.wantParts.scheme, gotScheme, "scheme")
			assert.Equal(t, tt.wantParts.host, gotHost, "host")
			assert.Equal(t, tt.wantParts.path, gotPath, "path")
			assert.Equal(t, tt.wantParts.port, gotPort, "port")
		})
	}
}

func TestFromProtoMessage(t *testing.T) {
	tests := []struct {
		name        string
		endpointspb []*endpointpb.Endpoint
		want        []Endpoint
		wantErr     bool
	}{
		{
			name: "static endpoints",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name: proto.String("host1_url1"),
					Url:  proto.String("http://host1:8080/url1"),
				},
				{
					Name:   proto.String("host2"),
					Url:    proto.String("https://host2.com"),
					Labels: map[string]string{"app": "frontend-cloudprober"},
				},
			},
			want: []Endpoint{
				{
					Name: "host1_url1",
					Labels: map[string]string{
						"__cp_scheme__": "http",
						"__cp_host__":   "host1",
						"__cp_path__":   "/url1",
					},
					Port: 8080,
				},
				{
					Name: "host2",
					Labels: map[string]string{
						"app":           "frontend-cloudprober",
						"__cp_scheme__": "https",
						"__cp_host__":   "host2.com",
						"__cp_path__":   "/",
					},
				},
			},
		},
		{
			name: "same keys error",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name: proto.String("host1_url1"),
					Url:  proto.String("http://host1:8080/url1"),
				},
				{
					Name: proto.String("host1_url1"),
					Url:  proto.String("http://host1:8080/url1"),
				},
			},
			wantErr: true,
		},
		{
			name: "different keys",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name: proto.String("host1"),
					Url:  proto.String("http://host1/url1"),
				},
				{
					Name: proto.String("host1"),
					Url:  proto.String("http://host1/url2"),
				},
			},
			want: []Endpoint{
				{
					Name: "host1",
					Labels: map[string]string{
						"__cp_scheme__": "http",
						"__cp_host__":   "host1",
						"__cp_path__":   "/url1",
					},
				},
				{
					Name: "host1",
					Labels: map[string]string{
						"__cp_scheme__": "http",
						"__cp_host__":   "host1",
						"__cp_path__":   "/url2",
					},
				},
			},
		},
		{
			name: "connect_to hostname and ip",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("origin-1.internal.example.com"),
				},
				{
					Name:      proto.String("web2.example.com"),
					ConnectTo: proto.String("192.0.2.10"),
				},
				{
					Name:      proto.String("web3.example.com"),
					ConnectTo: proto.String("2001:db8::1"),
				},
				{
					Name:      proto.String("frontend_canary"),
					Url:       proto.String("https://web.example.com/health"),
					ConnectTo: proto.String("canary.internal.example.com"),
				},
			},
			want: []Endpoint{
				{
					Name:      "web1.example.com",
					ConnectTo: "origin-1.internal.example.com",
				},
				{
					Name:      "web2.example.com",
					ConnectTo: "192.0.2.10",
				},
				{
					Name:      "web3.example.com",
					ConnectTo: "2001:db8::1",
				},
				{
					Name:      "frontend_canary",
					ConnectTo: "canary.internal.example.com",
					Labels: map[string]string{
						"__cp_scheme__": "https",
						"__cp_host__":   "web.example.com",
						"__cp_path__":   "/health",
					},
				},
			},
		},
		{
			name: "ip and connect_to mutually exclusive",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					Ip:        proto.String("192.0.2.10"),
					ConnectTo: proto.String("origin.internal"),
				},
			},
			wantErr: true,
		},
		{
			name: "invalid ip rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name: proto.String("web1.example.com"),
					Ip:   proto.String("origin.internal"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to with port rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("origin.internal:8443"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to ipv6 with port rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("[2001:db8::1]:8443"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to url rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("https://origin.internal"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to query fragment userinfo rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("user@origin.internal"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to query rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("origin.internal?a=1"),
				},
			},
			wantErr: true,
		},
		{
			name: "connect_to fragment rejected",
			endpointspb: []*endpointpb.Endpoint{
				{
					Name:      proto.String("web1.example.com"),
					ConnectTo: proto.String("origin.internal#frag"),
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromProtoMessage(tt.endpointspb)
			if (err != nil) != tt.wantErr {
				t.Errorf("FromProtoMessage() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			for i := range got {
				got[i].LastUpdated = time.Time{}
			}
			assert.Equal(t, tt.want, got, "endpoints")
		})
	}
}

type testResolver struct {
	data map[string]net.IP
}

func (tr *testResolver) Resolve(name string, ipVersion int) (net.IP, error) {
	if tr.data == nil {
		tr.data = make(map[string]net.IP)
	}
	if tr.data[name] == nil {
		return nil, fmt.Errorf("no such host: %s", name)
	}
	return tr.data[name], nil
}

func TestEndpointResolve(t *testing.T) {
	res := &testResolver{
		data: map[string]net.IP{
			"host1": net.ParseIP("10.10.3.4"),
			"host2": net.ParseIP("2001:db8::1"),
		},
	}

	tests := []struct {
		name        string
		ep          Endpoint
		ipVersion   int
		nilResolver bool
		opts        []ResolverOption
		wantIP      string
		wantErr     bool
	}{
		{
			name:   "contains valid ip",
			ep:     Endpoint{Name: "host0", IP: net.ParseIP("10.1.1.1")},
			wantIP: "10.1.1.1",
		},
		{
			name:        "contains valid ip with nil resolver",
			ep:          Endpoint{Name: "host0", IP: net.ParseIP("10.1.1.1")},
			nilResolver: true,
			wantIP:      "10.1.1.1",
		},
		{
			name:      "no ipv6",
			ep:        Endpoint{Name: "host0", IP: net.ParseIP("10.1.1.1")},
			ipVersion: 6,
			wantErr:   true,
		},
		{
			name:   "use_resolver",
			ep:     Endpoint{Name: "host1"},
			wantIP: "10.10.3.4",
		},
		{
			name:        "nil_resolver",
			ep:          Endpoint{Name: "host1"},
			nilResolver: true,
			wantErr:     true,
		},
		{
			name:   "use_host_label",
			ep:     Endpoint{Name: "host0", Labels: map[string]string{HostLabel: "host1"}},
			wantIP: "10.10.3.4",
		},
		{
			name:      "name_override",
			ep:        Endpoint{Name: "host0"},
			opts:      []ResolverOption{WithNameOverride("host2")},
			ipVersion: 6,
			wantIP:    "2001:db8::1",
		},
		{
			name:    "no host",
			ep:      Endpoint{Name: "host0"},
			opts:    []ResolverOption{WithNameOverride("host3")},
			wantErr: true,
		},
		{
			name:   "connect_to_overrides_name_and_host_label",
			ep:     Endpoint{Name: "host0", Labels: map[string]string{HostLabel: "host2"}, ConnectTo: "host1"},
			wantIP: "10.10.3.4",
		},
		{
			name:   "connect_to_overrides_name_override",
			ep:     Endpoint{Name: "host0", ConnectTo: "host1"},
			opts:   []ResolverOption{WithNameOverride("host2")},
			wantIP: "10.10.3.4",
		},
		{
			name:        "connect_to_ip_literal_with_nil_resolver",
			ep:          Endpoint{Name: "host0", ConnectTo: "192.0.2.10"},
			nilResolver: true,
			wantIP:      "192.0.2.10",
		},
		{
			name:        "connect_to_ip_literal_version_mismatch",
			ep:          Endpoint{Name: "host0", ConnectTo: "192.0.2.10"},
			ipVersion:   6,
			nilResolver: true,
			wantErr:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r Resolver = res
			if tt.nilResolver {
				r = nil
			}
			got, err := tt.ep.Resolve(tt.ipVersion, r, tt.opts...)
			if (err != nil) != tt.wantErr {
				t.Errorf("Endpoint.Resolve() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil {
				return
			}
			assert.Equal(t, tt.wantIP, got.String(), "resolved IP")
		})
	}
}

func TestEndpointClone(t *testing.T) {
	src := &Endpoint{
		Name: "ep-1",
		IP:   net.ParseIP("1.1.1.1"),
		Port: 80,
		Labels: map[string]string{
			"app": "cloudprober",
		},
	}
	cloned := src.Clone()
	assert.Equal(t, src, cloned, "cloned endpoint")
	cloned.Labels["app"] = "cloudprober2"
	assert.NotEqual(t, src, cloned, "cloned endpoint")
}
