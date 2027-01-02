package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	raff "github.com/rafftechnologies/raff-go"
)

const (
	lbTestID  = "e48aeebe-e314-4bd6-ab21-350e24b346f4"
	lbTestVPC = "fc2ab70f-86b8-471a-b06d-83c0910caac7"
	lbTestOne = "0b7f0c0e-58e6-4d0a-9a53-3f7f4f0c9b11"
	lbTestTwo = "9d2c1f7a-6a0b-4b57-8f0c-1c5e2d3a4b22"
	lbTestTag = "3c9e4d21-7b1a-4f7e-8a43-2e6d5c4b3a33"
	lbNewVPC  = "7a1c9e52-2b4d-4c6f-9e10-5d3b8f7a6c21"
)

// fakeLoadBalancerAPI keeps one load balancer and fills defaults as the API does.
type fakeLoadBalancerAPI struct {
	mu     sync.Mutex
	lb     map[string]any
	refuse string
	giveUp string // why a change of the address ends without one
	calls  []string
}

func (f *fakeLoadBalancerAPI) take(body map[string]any) {
	if v, ok := body["name"]; ok {
		f.lb["name"] = v
	}
	if v, ok := body["listeners"].([]any); ok {
		for _, raw := range v {
			l := raw.(map[string]any)
			if l["target_port"] == nil {
				l["target_port"] = l["port"]
				if l["protocol"] == "https" {
					l["target_port"] = float64(80)
				}
			}
			rules, _ := l["rules"].([]any)
			for _, raw := range rules {
				if r := raw.(map[string]any); r["target_port"] == nil {
					r["target_port"] = l["target_port"]
				}
			}
			h, _ := l["health_check"].(map[string]any)
			if h == nil {
				h = map[string]any{"type": "tcp", "interval_s": 2, "fall": 3, "rise": 2}
			}
			if h["path"] == nil {
				h["path"] = map[bool]string{true: "/", false: ""}[h["type"] == "http"]
			}
			l["health_check"] = h
		}
		f.lb["listeners"] = v
	}
	if v, ok := body["targets"]; ok {
		f.lb["targets"] = v
	}
	for _, k := range []string{"size", "ha_enabled", "domains"} {
		if v, ok := body[k]; ok {
			f.lb[k] = v
		}
	}
	monthly := map[any]float64{"small": 9.99, "medium": 16.99, "large": 31.99}[f.lb["size"]]
	if f.lb["ha_enabled"] == true {
		monthly *= 2
	}
	f.lb["price_per_month"] = monthly
	f.lb["max_connections"] = map[any]int{"small": 10000, "medium": 24000, "large": 51000}[f.lb["size"]]
}

func (f *fakeLoadBalancerAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	var body map[string]any
	if r.Method != http.MethodGet {
		b, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, r.Method+" "+strings.TrimSpace(string(b)))
		_ = json.Unmarshal(b, &body)
		if f.refuse != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"error":"` + f.refuse + `"}`))
			return
		}
	}
	delete(f.lb, "address_change") // it is over with the next question
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ip"):
		if f.giveUp != "" {
			f.lb["address_error"] = f.giveUp
		} else {
			f.lb["public_ip_id"], f.lb["public_ip"] = body["ip_id"], "203.0.113.42"
		}
		f.lb["address_change"] = map[string]any{"step": "building"}
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPost:
		f.lb = map[string]any{"id": lbTestID, "project_id": lbTestVPC, "vpc_id": body["vpc_id"], "region": "us-east", "status": "active", "public_ip": "203.0.113.24",
			"size": "small", "ha_enabled": false, "billing_type": "subscription"}
		f.lb["public_ip_id"] = lbTestTag
		if body["ip_id"] != nil {
			f.lb["public_ip_id"] = body["ip_id"]
		}
		if body["new_vpc"] != nil {
			f.lb["vpc_id"] = lbNewVPC
		}
		f.take(body)
		w.WriteHeader(http.StatusAccepted)
	case f.lb == nil:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Not found"}`))
		return
	case r.Method == http.MethodPatch:
		f.take(body)
	case r.Method == http.MethodDelete:
		f.lb = nil
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"deleting"}`))
		return
	}
	_ = json.NewEncoder(w).Encode(f.lb)
}

// apply plans cfg on state and applies it; the call it makes is the last of api.calls. changed is false when the
// plan is empty.
func (f *fakeLoadBalancerAPI) apply(t *testing.T, state *terraform.InstanceState, cfg map[string]any) (out *terraform.InstanceState, changed bool, problem string) {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	client := raff.NewFromToken("test", raff.SetBaseURL(srv.URL))
	r := resourceLoadBalancer()
	diff, err := r.SimpleDiff(context.Background(), state, terraform.NewResourceConfigRaw(cfg), client)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if diff == nil || diff.Empty() {
		return state, false, ""
	}
	out, diags := r.Apply(context.Background(), state, diff, client)
	if diags.HasError() {
		problem = diags[0].Summary
	}
	return out, true, problem
}

func lbConfig(listeners []any, more map[string]any) map[string]any {
	cfg := map[string]any{"name": "shop-lb", "vpc_id": lbTestVPC, "listener": listeners}
	for k, v := range more {
		cfg[k] = v
	}
	return cfg
}

func TestLoadBalancerSchema(t *testing.T) {
	if err := resourceLoadBalancer().InternalValidate(nil, true); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"raff_load_balancer", "raff_load_balancers"} {
		if err := New().DataSourcesMap[r].InternalValidate(nil, false); err != nil {
			t.Errorf("%s: %v", r, err)
		}
	}
	for v, ok := range map[string]bool{"198.51.100.0/24": true, "198.51.100.7/32": true, "0.0.0.0/0": true, "198.51.100.7": false, "198.51.100.7/24": false, "2001:db8::/32": false} {
		if _, errs := validateIPv4Network(v, "allowed_cidrs"); (len(errs) == 0) != ok {
			t.Errorf("%s: %v", v, errs)
		}
	}
}

func TestLoadBalancerLife(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	two := []any{map[string]any{"port": 80}, map[string]any{"port": 443, "allowed_cidrs": []any{"198.51.100.0/24"}}}
	cfg := lbConfig(two, map[string]any{"server_ids": []any{lbTestTwo, lbTestOne}})
	state, _, problem := api.apply(t, nil, cfg)
	if problem != "" || state.ID != lbTestID || state.Attributes["public_ip"] != "203.0.113.24" {
		t.Fatalf("create: %s %+v", problem, state)
	}
	if _, changed, _ := api.apply(t, state, cfg); changed {
		t.Error("the same configuration plans a change")
	}

	// A port that moves takes its left out target_port along.
	moved := []any{map[string]any{"port": 8080}, two[1]}
	state, _, problem = api.apply(t, state, lbConfig(moved, map[string]any{"server_ids": []any{lbTestTwo, lbTestOne}}))
	if last := api.calls[len(api.calls)-1]; problem != "" || !strings.Contains(last, `"port":8080`) || strings.Contains(last, `"target_port":80,`) || strings.Contains(last, `"targets"`) {
		t.Errorf("move: %s %s", problem, last)
	}
	if state.Attributes["listener.0.target_port"] != "8080" {
		t.Errorf("target_port: %s", state.Attributes["listener.0.target_port"])
	}

	// Servers to a tag, then to nobody: only the targets are sent.
	byTag := lbConfig(moved, map[string]any{"tag_id": lbTestTag})
	state, _, problem = api.apply(t, state, byTag)
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"targets":{"tag_id":"`+lbTestTag+`"}}` {
		t.Errorf("tag: %s %s", problem, last)
	}

	// A refused change stays planned.
	api.refuse = "not in this VPC"
	after, _, problem := api.apply(t, state, lbConfig(moved, map[string]any{"server_ids": []any{lbTestOne}}))
	if problem == "" || after.Attributes["tag_id"] != lbTestTag {
		t.Errorf("refused: %q, the state says %q", problem, after.Attributes["tag_id"])
	}
	api.refuse = ""

	state, _, problem = api.apply(t, state, lbConfig(moved, nil))
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"targets":{"server_ids":[]}}` {
		t.Errorf("nobody: %s %s", problem, last)
	}

	// Gone outside Terraform: the next plan creates it.
	api.lb = nil
	srv := httptest.NewServer(api)
	defer srv.Close()
	read, diags := resourceLoadBalancer().RefreshWithoutUpgrade(context.Background(), state, raff.NewFromToken("test", raff.SetBaseURL(srv.URL)))
	if diags.HasError() || read != nil {
		t.Errorf("gone: %v %+v", diags, read)
	}
}

// Size and backup gateway change in place, and what depends on them is not planned with the old price.
func TestLoadBalancerSize(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	port := []any{map[string]any{"port": 80}}
	state, _, problem := api.apply(t, nil, lbConfig(port, nil))
	if problem != "" || state.Attributes["size"] != "small" || state.Attributes["ha_enabled"] != "false" || state.Attributes["billing_type"] != "subscription" || state.Attributes["price_per_month"] != "9.99" {
		t.Fatalf("defaults: %s %+v", problem, state.Attributes)
	}
	big := lbConfig(port, map[string]any{"size": "medium", "ha_enabled": true})
	diff, err := resourceLoadBalancer().SimpleDiff(context.Background(), state, terraform.NewResourceConfigRaw(big), nil)
	if err != nil || diff.RequiresNew() || !diff.Attributes["price_per_month"].NewComputed || !diff.Attributes["max_connections"].NewComputed {
		t.Errorf("plan: %v %+v", err, diff)
	}
	state, _, problem = api.apply(t, state, big)
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"ha_enabled":true,"size":"medium"}` {
		t.Errorf("bigger: %s %s", problem, last)
	}
	if state.Attributes["price_per_month"] != "33.98" || state.Attributes["max_connections"] != "24000" {
		t.Errorf("price: %+v", state.Attributes)
	}
	if _, changed, _ := api.apply(t, state, big); changed {
		t.Error("the new size plans a change")
	}

	// A change nobody could pay stays planned.
	api.refuse = "the balance and the card could not pay it"
	after, _, problem := api.apply(t, state, lbConfig(port, map[string]any{"size": "large", "ha_enabled": true}))
	if !strings.Contains(problem, "could not pay") || after.Attributes["size"] != "medium" {
		t.Errorf("unpaid: %q, the state says %s", problem, after.Attributes["size"])
	}
	api.refuse = ""

	state, _, problem = api.apply(t, state, lbConfig(port, nil))
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"ha_enabled":false,"size":"small"}` || state.Attributes["size"] != "small" {
		t.Errorf("back: %s %s", problem, last)
	}
}

// The address changes in place, after the other changes, and a change that was given up stays planned.
func TestLoadBalancerIP(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	port := []any{map[string]any{"port": 80}}
	with := func(ip string, more map[string]any) map[string]any {
		cfg := lbConfig(port, more)
		if ip != "" {
			cfg["ip_id"] = ip
		}
		return cfg
	}
	state, _, problem := api.apply(t, nil, with(lbTestOne, nil))
	if last := api.calls[len(api.calls)-1]; problem != "" || !strings.Contains(last, `"ip_id":"`+lbTestOne+`"`) || state.Attributes["ip_id"] != lbTestOne {
		t.Fatalf("create: %s %s", problem, last)
	}
	if _, changed, _ := api.apply(t, state, with("", nil)); changed {
		t.Error("an ip_id that is left out plans a change")
	}
	cfg := with(lbTestTwo, map[string]any{"size": "medium"})
	diff, err := resourceLoadBalancer().SimpleDiff(context.Background(), state, terraform.NewResourceConfigRaw(cfg), nil)
	if err != nil || diff.RequiresNew() || !diff.Attributes["public_ip"].NewComputed {
		t.Errorf("plan: %v %+v", err, diff)
	}
	state, _, problem = api.apply(t, state, cfg)
	if n := len(api.calls); problem != "" || api.calls[n-2] != `PATCH {"size":"medium"}` || api.calls[n-1] != `POST {"ip_id":"`+lbTestTwo+`","server_gets":"new_address"}` {
		t.Errorf("change: %s %v", problem, api.calls)
	}
	if state.Attributes["ip_id"] != lbTestTwo || state.Attributes["public_ip"] != "203.0.113.42" {
		t.Errorf("state: %+v", state.Attributes)
	}
	api.giveUp = "It could not reach all of your servers."
	after, _, problem := api.apply(t, state, with(lbTestOne, map[string]any{"size": "medium"}))
	if !strings.Contains(problem, api.giveUp) || after.Attributes["ip_id"] != lbTestTwo {
		t.Errorf("given up: %q, the state says %s", problem, after.Attributes["ip_id"])
	}
}

func TestLoadBalancerNewVPC(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	config := func(vpc map[string]any, more map[string]any) map[string]any {
		cfg := lbConfig([]any{map[string]any{"port": 80}}, more)
		delete(cfg, "vpc_id")
		if vpc != nil {
			cfg["new_vpc"] = []any{vpc}
		}
		return cfg
	}
	servers := map[string]any{"server_ids": []any{lbTestOne}, "standby_region": "eu-central"}
	cfg := config(map[string]any{"name": "shop"}, servers)
	state, _, problem := api.apply(t, nil, cfg)
	if sent := api.calls[0]; problem != "" || !strings.Contains(sent, `"new_vpc":{"name":"shop"}`) || strings.Contains(sent, `"vpc_id"`) ||
		!strings.Contains(sent, `"standby_region":"eu-central"`) || state.Attributes["vpc_id"] != lbNewVPC {
		t.Fatalf("create: %s %s %+v", problem, sent, state)
	}
	byID := config(nil, servers)
	byID["vpc_id"] = lbNewVPC
	for what, same := range map[string]map[string]any{
		"the same configuration":  cfg,
		"another name and range":  config(map[string]any{"name": "store", "cidr": "10.30.0.0/24"}, servers),
		"the VPC named by its ID": byID,
	} {
		if _, changed, _ := api.apply(t, state, same); changed {
			t.Errorf("%s plans a change", what)
		}
	}

	// Imported: the state knows no new_vpc.
	srv := httptest.NewServer(api)
	defer srv.Close()
	client := raff.NewFromToken("test", raff.SetBaseURL(srv.URL))
	imported, diags := resourceLoadBalancer().RefreshWithoutUpgrade(context.Background(), &terraform.InstanceState{ID: lbTestID}, client)
	if diags.HasError() {
		t.Fatal(diags)
	}
	if _, changed, _ := api.apply(t, imported, cfg); changed {
		t.Error("an imported one plans a change")
	}

	// Both or none is refused before any call.
	both := config(map[string]any{"name": "shop"}, nil)
	both["vpc_id"] = lbTestVPC
	for what, bad := range map[string]map[string]any{"both": both, "none": config(nil, nil)} {
		if diags := resourceLoadBalancer().Validate(terraform.NewResourceConfigRaw(bad)); !diags.HasError() {
			t.Errorf("%s is not refused", what)
		}
	}
}

func TestLoadBalancerConnectServers(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	port := []any{map[string]any{"port": 80}}
	one := map[string]any{"server_ids": []any{lbTestOne}}
	state, _, problem := api.apply(t, nil, lbConfig(port, one))
	if problem != "" || strings.Contains(api.calls[0], "connect_servers") {
		t.Fatalf("create: %s %s", problem, api.calls[0])
	}

	// Turned on, it adds the servers there are. It goes with every later change of the servers, and with no other.
	on := lbConfig(port, map[string]any{"server_ids": []any{lbTestOne}, "connect_servers": true})
	state, _, problem = api.apply(t, state, on)
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"connect_servers":true,"targets":{"server_ids":["`+lbTestOne+`"]}}` {
		t.Errorf("on: %s %s", problem, last)
	}
	if _, changed, _ := api.apply(t, state, on); changed {
		t.Error("connect_servers plans a change again")
	}
	tag := lbConfig(port, map[string]any{"tag_id": lbTestTag, "connect_servers": true, "standby_region": "eu-central"})
	state, _, problem = api.apply(t, state, tag)
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"connect_servers":true,"targets":{"standby_region":"eu-central","tag_id":"`+lbTestTag+`"}}` {
		t.Errorf("tag: %s %s", problem, last)
	}
	tag["name"] = "store-lb"
	state, _, problem = api.apply(t, state, tag)
	if last := api.calls[len(api.calls)-1]; problem != "" || last != `PATCH {"name":"store-lb"}` {
		t.Errorf("name: %s %s", problem, last)
	}

	// Taken out: nothing to tell the API.
	calls := len(api.calls)
	delete(tag, "connect_servers")
	state, _, problem = api.apply(t, state, tag)
	if problem != "" || len(api.calls) != calls {
		t.Errorf("off: %s %v", problem, api.calls[calls:])
	}
	if _, changed, _ := api.apply(t, state, tag); changed {
		t.Error("connect_servers taken out plans a change again")
	}

	// A server that could not join is left out. The apply says so, and the next plan shows it again.
	api.lb["status_detail"] = "web-02 could not join the VPC. It gets no visitors."
	d := resourceLoadBalancer().Data(state)
	srv := httptest.NewServer(api)
	defer srv.Close()
	if diags := waitForLoadBalancer(context.Background(), d, raff.NewFromToken("test", raff.SetBaseURL(srv.URL)), "update"); diags.HasError() || len(diags) != 1 || !strings.Contains(diags[0].Detail, "web-02") {
		t.Errorf("left out: %+v", diags)
	}
}

// An http check with no path asks for "/", and that is no change. One taken out goes back to the default.
func TestLoadBalancerRegion(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	port := []any{map[string]any{"port": 80}}
	left := lbConfig(port, nil)
	state, _, problem := api.apply(t, nil, left)
	if problem != "" || strings.Contains(api.calls[0], `"region"`) {
		t.Fatalf("left out: %s %s", problem, api.calls[0])
	}
	if _, changed, _ := api.apply(t, state, left); changed {
		t.Error("left out plans a change")
	}
	if !resourceLoadBalancer().Schema["region"].ForceNew {
		t.Error("a new region must replace the load balancer")
	}

	api = &fakeLoadBalancerAPI{}
	_, _, problem = api.apply(t, nil, lbConfig(port, map[string]any{"region": "eu-central"}))
	if problem != "" || !strings.Contains(api.calls[0], `"region":"eu-central"`) {
		t.Errorf("given: %s %s", problem, api.calls[0])
	}
}

func TestLoadBalancerHTTPS(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	tcp := lbConfig([]any{map[string]any{"port": 443}}, nil)
	state, _, problem := api.apply(t, nil, tcp)
	if problem != "" || strings.Contains(api.calls[0], "domains") || !strings.Contains(api.calls[0], `"protocol":"tcp"`) {
		t.Fatalf("tcp: %s %s", problem, api.calls[0])
	}

	// HTTPS on: the servers' 443 does not stay, they get plain HTTP on 80.
	rules := func(target any) []any {
		api := map[string]any{"path": "/api", "server_ids": []any{lbTestTwo}}
		if target != nil {
			api["target_port"] = target
		}
		return []any{api, map[string]any{"domain": "admin.example.com", "target_port": 9000}}
	}
	https := func(more map[string]any) map[string]any {
		l := map[string]any{"port": 443, "protocol": "https", "sticky": true, "rule": rules(nil)}
		for k, v := range more {
			l[k] = v
		}
		return lbConfig([]any{l}, map[string]any{"domains": []any{"example.com", "admin.example.com"}})
	}
	on := https(nil)
	state, _, problem = api.apply(t, state, on)
	last := api.calls[len(api.calls)-1]
	if problem != "" || strings.Contains(last, `"target_port":443`) || !strings.Contains(last, `"domains":["admin.example.com","example.com"]`) ||
		!strings.Contains(last, `"rules":[{"path":"/api","server_ids":["`+lbTestTwo+`"]},{"domain":"admin.example.com","target_port":9000}]`) || !strings.Contains(last, `"sticky":true`) {
		t.Errorf("on: %s %s", problem, last)
	}
	if state.Attributes["listener.0.target_port"] != "80" {
		t.Errorf("target_port: %s", state.Attributes["listener.0.target_port"])
	}
	if _, changed, _ := api.apply(t, state, on); changed {
		t.Error("the same configuration plans a change")
	}

	// A rule with no port of its own follows the listener's.
	state, _, problem = api.apply(t, state, https(map[string]any{"target_port": 8080}))
	if last = api.calls[len(api.calls)-1]; problem != "" || !strings.Contains(last, `"target_port":8080}]`) || strings.Contains(last, `"target_port":80,`) || !strings.Contains(last, `{"path":"/api","server_ids":["`+lbTestTwo+`"]}`) {
		t.Errorf("follows: %s %s", problem, last)
	}
	same := https(map[string]any{"target_port": 8080, "rule": rules(8080)})
	state, _, _ = api.apply(t, state, same)
	if _, changed, _ := api.apply(t, state, same); changed {
		t.Error("a rule's port that is written down plans a change")
	}

	// Off again: the domains go too.
	state, _, problem = api.apply(t, state, tcp)
	if last = api.calls[len(api.calls)-1]; problem != "" || !strings.Contains(last, `"domains":[]`) || strings.Contains(last, "rules") || strings.Contains(last, `"target_port":80`) {
		t.Errorf("off: %s %s", problem, last)
	}
	if _, changed, _ := api.apply(t, state, tcp); changed {
		t.Error("off plans a change")
	}

	for d, ok := range map[string]bool{"example.com": true, "xn--mnchen-3ya.example": true, "a.b.example.com": true, "Example.com": false, "*.example.com": false, "example.com.": false, "example": false, "203.0.113.24": false} {
		if _, errs := validateLBDomain(d, "domains"); (len(errs) == 0) != ok {
			t.Errorf("%s: %v", d, errs)
		}
	}
	for p, ok := range map[string]bool{"/api": true, "/a/b": true, "/api/": false, "api": false, "/": false, "/a b": false} {
		if lbRulePathRe.MatchString(p) != ok {
			t.Errorf("path %q", p)
		}
	}
}

// A rule can name a server from outside the VPC: the API must hear that it may join.
func TestLoadBalancerRuleServersJoin(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	cfg := func(rule map[string]any) map[string]any {
		l := map[string]any{"port": 80, "protocol": "http"}
		if rule != nil {
			l["rule"] = []any{rule}
		}
		return lbConfig([]any{l}, map[string]any{"connect_servers": true})
	}
	state, _, _ := api.apply(t, nil, cfg(nil))
	state, _, problem := api.apply(t, state, cfg(map[string]any{"path": "/api", "server_ids": []any{lbTestTwo}}))
	if last := api.calls[len(api.calls)-1]; problem != "" || !strings.Contains(last, `"connect_servers":true`) {
		t.Errorf("named: %s %s", problem, last)
	}
	_, _, problem = api.apply(t, state, cfg(map[string]any{"path": "/api", "target_port": 8080}))
	if last := api.calls[len(api.calls)-1]; problem != "" || strings.Contains(last, "connect_servers") {
		t.Errorf("not named: %s %s", problem, last)
	}
}

func TestLoadBalancerHealthCheck(t *testing.T) {
	api := &fakeLoadBalancerAPI{}
	cfg := lbConfig([]any{map[string]any{"port": 80, "health_check": []any{map[string]any{"type": "http"}}}}, nil)
	state, _, problem := api.apply(t, nil, cfg)
	if problem != "" {
		t.Fatal(problem)
	}
	if _, changed, _ := api.apply(t, state, cfg); changed {
		t.Error("an http check with no path plans a change")
	}
	plain := lbConfig([]any{map[string]any{"port": 80}}, nil)
	state, changed, problem := api.apply(t, state, plain)
	if last := api.calls[len(api.calls)-1]; !changed || problem != "" || strings.Contains(last, "health_check") {
		t.Errorf("taken out: %v %s %s", changed, problem, last)
	}
	if _, changed, _ = api.apply(t, state, plain); changed {
		t.Error("the default check plans a change")
	}
}
