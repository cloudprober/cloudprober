// Copyright 2026 The Cloudprober Authors.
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

package resolver

import (
	"context"
	"net"
	"testing"
)

func TestResolveRules(t *testing.T) {
	var lookedUp []string
	r := New(
		WithResolveFunc(func(ctx context.Context, network, host string) ([]net.IP, error) {
			lookedUp = append(lookedUp, host)
			return []net.IP{net.ParseIP("203.0.113.9")}, nil
		}),
		WithRules([]Rule{
			{Domain: "example.com", MatchSubdomains: true, Address: "10.1.2.3"},
			{Domain: "api.example.com", MatchSubdomains: true, Address: "lb.internal"},
		}),
	)

	ip, err := r.Resolve("API.example.com", 4)
	if err != nil {
		t.Fatalf("specific rule: %v", err)
	}
	if ip.String() != "203.0.113.9" {
		t.Fatalf("specific rule resolved to %s, want the address hostname's IP", ip)
	}
	if len(lookedUp) != 1 || lookedUp[0] != "lb.internal" {
		t.Fatalf("specific rule looked up %v, want [lb.internal]", lookedUp)
	}

	ip, err = r.Resolve("www.example.com.", 4)
	if err != nil || ip.String() != "10.1.2.3" {
		t.Fatalf("parent rule: ip=%v err=%v", ip, err)
	}
	if len(lookedUp) != 1 {
		t.Fatalf("parent rule should not resolve its IP address, lookups=%v", lookedUp)
	}

	ip, err = r.Resolve("other.test", 4)
	if err != nil || ip.String() != "203.0.113.9" {
		t.Fatalf("unmatched name: ip=%v err=%v", ip, err)
	}
	if lookedUp[len(lookedUp)-1] != "other.test" {
		t.Fatalf("unmatched name was not looked up, lookups=%v", lookedUp)
	}
}

func TestResolveRuleExactDomain(t *testing.T) {
	r := New(WithRules([]Rule{
		{Domain: "example.com", MatchSubdomains: false, Address: "10.9.9.9"},
	}))

	ip, err := r.Resolve("example.com", 0)
	if err != nil || ip.String() != "10.9.9.9" {
		t.Fatalf("exact domain: ip=%v err=%v", ip, err)
	}

	// www.example.com does not match, and there is no resolve func override,
	// so this only checks that the rule did not short-circuit it to the IP.
	// A refused lookup is fine; a returned 10.9.9.9 is not.
	ip, err = r.Resolve("www.example.com", 4)
	if err == nil && ip.String() == "10.9.9.9" {
		t.Fatal("subdomain matched a rule with match_subdomains false")
	}
}

func TestResolveRuleIPVersion(t *testing.T) {
	r := New(WithRules([]Rule{
		{Domain: "example.com", MatchSubdomains: true, Address: "10.1.2.3"},
	}))
	if _, err := r.Resolve("example.com", 6); err == nil {
		t.Fatal("IPv4 rule address matched an IPv6 lookup")
	}
}

func TestPrepareRulesRejectsBadInput(t *testing.T) {
	if _, err := prepareRules([]Rule{{Domain: "", Address: "10.1.2.3"}}); err == nil {
		t.Fatal("empty domain was accepted")
	}
	if _, err := prepareRules([]Rule{{Domain: "example.com", Address: "host:443"}}); err == nil {
		t.Fatal("address with a port was accepted")
	}
}
