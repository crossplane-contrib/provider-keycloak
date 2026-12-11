package config

import (
	"strings"
	"testing"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// TestUserRequiredActionsCustomDiff locks in the drift suppression for
// keycloak_user.required_actions. The field is in LateInitializer.IgnoredFields
// (so Keycloak clearing an action on login is not fought back), but without
// this custom diff an unset spec.forProvider.requiredActions is planned as
// "remove all actions" whenever Keycloak reports pending ones, and the managed
// resource never becomes up to date: it is reconciled in a tight loop.
func TestUserRequiredActionsCustomDiff(t *testing.T) {
	flavours := map[string]func() (*ujconfig.Provider, error){
		"cluster":    func() (*ujconfig.Provider, error) { return GetProvider(true) },
		"namespaced": func() (*ujconfig.Provider, error) { return GetProviderNamespaced(true) },
	}

	requiredActionsDiff := func() *terraform.InstanceDiff {
		return &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{
			"required_actions.#":          {Old: "2", New: "0"},
			"required_actions.1234567890": {Old: "UPDATE_PASSWORD", New: "", NewRemoved: true},
			"required_actions.987654321":  {Old: "VERIFY_EMAIL", New: "", NewRemoved: true},
			"first_name":                  {Old: "Old", New: "New"},
		}}
	}

	for flavourName, get := range flavours {
		t.Run(flavourName, func(t *testing.T) {
			p, err := get()
			if err != nil {
				t.Fatalf("loading provider: %v", err)
			}
			r, ok := p.Resources["keycloak_user"]
			if !ok {
				t.Fatalf("keycloak_user: resource not registered in provider")
			}
			if r.TerraformCustomDiff == nil {
				t.Fatalf("keycloak_user: TerraformCustomDiff not configured")
			}

			t.Run("unset in spec drops required_actions from the diff", func(t *testing.T) {
				cfg := &terraform.ResourceConfig{Raw: map[string]any{"username": "u"}}
				got, err := r.TerraformCustomDiff(requiredActionsDiff(), nil, cfg)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				for k := range got.Attributes {
					if strings.HasPrefix(k, "required_actions.") {
						t.Errorf("diff still contains %q", k)
					}
				}
				if _, ok := got.Attributes["first_name"]; !ok {
					t.Errorf("unrelated attribute first_name was dropped from the diff")
				}
			})

			t.Run("set in spec keeps required_actions in the diff", func(t *testing.T) {
				cfg := &terraform.ResourceConfig{Raw: map[string]any{
					"username":         "u",
					"required_actions": []any{"UPDATE_PASSWORD"},
				}}
				got, err := r.TerraformCustomDiff(requiredActionsDiff(), nil, cfg)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(got.Attributes) != len(requiredActionsDiff().Attributes) {
					t.Errorf("diff changed although required_actions is set in spec: got %d attributes, want %d",
						len(got.Attributes), len(requiredActionsDiff().Attributes))
				}
			})

			t.Run("nil diff is passed through", func(t *testing.T) {
				got, err := r.TerraformCustomDiff(nil, nil, &terraform.ResourceConfig{})
				if err != nil || got != nil {
					t.Errorf("got (%v, %v), want (nil, nil)", got, err)
				}
			})
		})
	}
}
