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
	"fmt"
	"net"
	"sort"
	"strings"

	targetspb "github.com/cloudprober/cloudprober/targets/proto"
)

// Rule maps a domain to an address. See Resolve.
type Rule struct {
	// Domain is matched case-insensitively, without a trailing dot.
	Domain string
	// MatchSubdomains reports whether names under Domain match. The domain
	// itself always matches. Proto rules default this to true.
	MatchSubdomains bool
	// Address is the hostname or IP that matching names resolve to.
	Address string
}

func (rule Rule) matches(name string) bool {
	if name == rule.Domain {
		return true
	}
	return rule.MatchSubdomains && strings.HasSuffix(name, "."+rule.Domain)
}

func (r *resolverImpl) setRules(rules []Rule) {
	r.rulesMu.Lock()
	r.rules = rules
	r.rulesMu.Unlock()
}

// ApplyRules validates rules and installs them on an existing resolver. The
// shared resolver is a singleton, so this is how a process updates it after
// the first lookup.
func ApplyRules(r Resolver, rules []Rule) error {
	prepared, err := prepareRules(rules)
	if err != nil {
		return err
	}
	impl, ok := r.(*resolverImpl)
	if !ok {
		return fmt.Errorf("resolver does not support resolve rules")
	}
	impl.setRules(prepared)
	return nil
}

// RulesFromProto converts config rules into resolver rules. An unset
// match_subdomains stays true, which is the proto default.
func RulesFromProto(pbs []*targetspb.ResolveRule) ([]Rule, error) {
	rules := make([]Rule, 0, len(pbs))
	for _, pb := range pbs {
		if pb == nil {
			continue
		}
		rules = append(rules, Rule{
			Domain:          pb.GetDomain(),
			MatchSubdomains: pb.GetMatchSubdomains(),
			Address:         pb.GetAddress(),
		})
	}
	return prepareRules(rules)
}

func prepareRules(rules []Rule) ([]Rule, error) {
	out := make([]Rule, len(rules))
	for i, rule := range rules {
		rule.Domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rule.Domain)), ".")
		rule.Address = strings.TrimSuffix(strings.TrimSpace(rule.Address), ".")
		if rule.Domain == "" || strings.ContainsAny(rule.Domain, " /\\") {
			return nil, fmt.Errorf("resolve rule %d: invalid domain %q", i, rules[i].Domain)
		}
		if !validAddress(rule.Address) {
			return nil, fmt.Errorf("resolve rule %d: invalid address %q", i, rules[i].Address)
		}
		out[i] = rule
	}
	sort.SliceStable(out, func(i, j int) bool {
		return len(out[i].Domain) > len(out[j].Domain)
	})
	return out, nil
}

func validAddress(address string) bool {
	if address == "" || strings.ContainsAny(address, " /\\?#@") {
		return false
	}
	if net.ParseIP(address) != nil {
		return true
	}
	// A hostname: labels of letters, digits and hyphens, separated by dots.
	if strings.Contains(address, ":") {
		return false
	}
	for _, label := range strings.Split(address, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, c := range label {
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
			default:
				return false
			}
		}
	}
	return true
}
