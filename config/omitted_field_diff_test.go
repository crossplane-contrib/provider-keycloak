package config

import (
	"context"
	"sort"
	"strings"
	"testing"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestUnconfiguredClientFlowOverrideDiff(t *testing.T) {
	providers := map[string]func(bool) (*ujconfig.Provider, error){
		"cluster":    GetProvider,
		"namespaced": GetProviderNamespaced,
	}
	resources := map[string]map[string]any{
		"keycloak_openid_client": {"realm_id": "test", "client_id": "example", "access_type": "CONFIDENTIAL"},
		"keycloak_saml_client":   {"realm_id": "test", "client_id": "example"},
	}
	const field = "authentication_flow_binding_overrides"
	observed := []any{map[string]any{"browser_id": "browser-flow", "direct_grant_id": "grant-flow"}}
	cases := []struct {
		name       string
		configured []any
		wantDiff   bool
	}{
		{name: "both omitted"},
		{name: "direct grant omitted", configured: []any{map[string]any{"browser_id": "browser-flow"}}},
		{name: "browser omitted", configured: []any{map[string]any{"direct_grant_id": "grant-flow"}}},
		{name: "configured browser changed", configured: []any{map[string]any{"browser_id": "other-flow", "direct_grant_id": "grant-flow"}}, wantDiff: true},
		{name: "configured direct grant changed", configured: []any{map[string]any{"browser_id": "browser-flow", "direct_grant_id": "other-flow"}}, wantDiff: true},
		{name: "configured browser cleared", configured: []any{map[string]any{"browser_id": "", "direct_grant_id": "grant-flow"}}, wantDiff: true},
		{name: "configured direct grant cleared", configured: []any{map[string]any{"browser_id": "browser-flow", "direct_grant_id": ""}}, wantDiff: true},
	}
	for flavour, get := range providers {
		t.Run(flavour, func(t *testing.T) {
			p, err := get(false)
			if err != nil {
				t.Fatal(err)
			}
			for resourceName, base := range resources {
				t.Run(resourceName, func(t *testing.T) {
					r := p.Resources[resourceName]
					if r == nil {
						t.Fatalf("resource %s not found", resourceName)
					}
					for _, tc := range cases {
						t.Run(tc.name, func(t *testing.T) {
							for _, withUnrelatedChange := range []bool{false, true} {
								name := "no unrelated change"
								if withUnrelatedChange {
									name = "unrelated change"
								}
								t.Run(name, func(t *testing.T) {
									desired := cloneDiffParams(base)
									desired["enabled"] = !withUnrelatedChange
									if tc.configured != nil {
										desired[field] = tc.configured
									}
									state := cloneDiffParams(base)
									state["enabled"] = true
									state[field] = observed
									diff := omittedFieldTestDiff(t, r, desired, state)
									assertFieldDiff(t, diff, field, tc.wantDiff)
									assertFieldDiff(t, diff, "enabled", withUnrelatedChange)
								})
							}
						})
					}
				})
			}
		})
	}
}

func TestUnconfiguredProtocolMapperDefaultsDiff(t *testing.T) {
	providers := map[string]func(bool) (*ujconfig.Provider, error){
		"cluster":    GetProvider,
		"namespaced": GetProviderNamespaced,
	}
	resources := map[string]map[string]any{
		"keycloak_generic_protocol_mapper": {
			"realm_id": "test", "client_scope_id": "scope", "protocol": "openid-connect", "protocol_mapper": "oidc-group-membership-mapper",
		},
		"keycloak_generic_client_protocol_mapper": {
			"realm_id": "test", "client_id": "client", "protocol": "openid-connect", "protocol_mapper": "oidc-group-membership-mapper",
		},
	}
	for flavour, get := range providers {
		t.Run(flavour, func(t *testing.T) {
			p, err := get(false)
			if err != nil {
				t.Fatal(err)
			}
			for resourceName, base := range resources {
				t.Run(resourceName, func(t *testing.T) {
					r := p.Resources[resourceName]
					if r == nil {
						t.Fatalf("resource %s not found", resourceName)
					}
					for _, tc := range []struct {
						name       string
						config     map[string]any
						wantDiff   bool
						changedKey string
					}{
						{name: "server default omitted", config: map[string]any{"claim.name": "groups"}},
						{name: "configured claim changed", config: map[string]any{"claim.name": "new-groups"}, wantDiff: true, changedKey: "config.claim.name"},
						{name: "configured default changed", config: map[string]any{"claim.name": "groups", "introspection.token.claim": "false"}, wantDiff: true, changedKey: "config.introspection.token.claim"},
					} {
						t.Run(tc.name, func(t *testing.T) {
							for _, withUnrelatedChange := range []bool{false, true} {
								name := "no unrelated change"
								if withUnrelatedChange {
									name = "unrelated change"
								}
								t.Run(name, func(t *testing.T) {
									desired := cloneDiffParams(base)
									desired["name"] = "old-name"
									if withUnrelatedChange {
										desired["name"] = "new-name"
									}
									desired["config"] = tc.config
									state := cloneDiffParams(base)
									state["name"] = "old-name"
									state["config"] = map[string]any{"claim.name": "groups", "introspection.token.claim": "true"}
									diff := omittedFieldTestDiff(t, r, desired, state)
									assertFieldDiff(t, diff, "config", tc.wantDiff)
									if tc.wantDiff {
										assertFieldDiff(t, diff, tc.changedKey, true)
									}
									assertFieldDiff(t, diff, "name", withUnrelatedChange)
								})
							}
						})
					}
				})
			}
		})
	}
}

func cloneDiffParams(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func omittedFieldTestDiff(t *testing.T, r *ujconfig.Resource, desired, observed map[string]any) *terraform.InstanceDiff {
	t.Helper()
	sm := schema.InternalMap(r.TerraformResource.Schema)
	data, err := sm.Data(&terraform.InstanceState{ID: "test-id", Attributes: map[string]string{"id": "test-id"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range observed {
		if err := data.Set(key, value); err != nil {
			t.Fatalf("setting observed %s: %v", key, err)
		}
	}
	state := data.State()
	if state == nil {
		t.Fatal("expected an existing Terraform state")
	}
	cfg := terraform.NewResourceConfigRaw(desired)
	diff, err := sm.Diff(context.Background(), state, cfg, r.TerraformResource.CustomizeDiff, nil, false)
	if err != nil {
		t.Fatalf("computing Terraform diff: %v", err)
	}
	if r.TerraformCustomDiff != nil {
		diff, err = r.TerraformCustomDiff(diff, state, cfg)
		if err != nil {
			t.Fatalf("applying custom diff: %v", err)
		}
	}
	return diff
}

func assertFieldDiff(t *testing.T, diff *terraform.InstanceDiff, field string, want bool) {
	t.Helper()
	var keys []string
	if diff != nil {
		for key := range diff.Attributes {
			if key == field || strings.HasPrefix(key, field+".") {
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	if got := len(keys) != 0; got != want {
		t.Errorf("diff for %q = %v, want present=%t", field, keys, want)
	}
}
