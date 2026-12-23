package externalname

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/crossplane-contrib/provider-keycloak/apis/cluster"
	roles "github.com/crossplane-contrib/provider-keycloak/apis/cluster/user/v1alpha1"
	users "github.com/crossplane-contrib/provider-keycloak/apis/cluster/user/v1alpha2"
	"github.com/crossplane-contrib/provider-keycloak/config/user"
	"github.com/crossplane-contrib/provider-keycloak/internal/apis"
)

const userID = "keycloak-user-id"

// Exercise Upjet's SDK Create and Observe with an in-memory Keycloak user.
// A fresh operation store on each connect forces state reconstruction by ID.
func connectUser(ctx context.Context, t *testing.T, c client.Client, u *users.User, id *string) managed.ExternalClient {
	t.Helper()
	cfg := &config.Resource{ExternalName: user.UserIdentifierFromIdentifyingProperties}
	cfg.TerraformResource = &schema.Resource{
		Schema: map[string]*schema.Schema{
			"realm_id": {Type: schema.TypeString, Required: true},
			"username": {Type: schema.TypeString, Required: true},
		},
		CreateContext: func(_ context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
			*id = userID
			d.SetId(*id)
			return nil
		},
		ReadContext: func(context.Context, *schema.ResourceData, any) diag.Diagnostics { return nil },
	}
	cfg.Sensitive.AdditionalConnectionDetailsFn = config.NopAdditionalConnectionDetails
	cfg.ExternalName.GetIDFn = func(_ context.Context, name string, params, _ map[string]any) (string, error) {
		if name != "" {
			return name, nil
		}
		if params["realm_id"] != "master" || params["username"] != "admin" {
			t.Fatal("missing identifying properties")
		}
		return *id, nil
	}
	setup := func(context.Context, client.Client, resource.Managed) (terraform.Setup, error) {
		return terraform.Setup{}, nil
	}
	log := logging.NewNopLogger()
	conn := controller.NewTerraformPluginSDKConnector(c, setup, cfg, controller.NewOperationStore(log),
		controller.WithTerraformPluginSDKLogger(log),
		controller.WithTerraformPluginSDKManagementPolicies(true))
	ext, err := conn.Connect(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	return ext
}

func TestObserveRepairsMissingExternalName(t *testing.T) {
	ctx := t.Context()
	s := runtime.NewScheme()
	if err := cluster.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(cluster.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	u := &users.User{}
	u.Name = "admin"
	u.Spec.ForProvider.RealmID = new("master")
	u.Spec.ForProvider.Username = new("admin")
	u.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate}
	failed := errors.New("annotation write failed")
	patches := 0
	c := &kubeClient{fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(u).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				return failed
			}
			return c.Patch(ctx, obj, p, opts...)
		},
	}).Build()}
	if err := c.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	var id string
	ext := connectUser(ctx, t, c, u, &id)
	if obs, err := ext.Observe(ctx, u); err != nil || obs.ResourceExists {
		t.Fatalf("initial observe: %+v, %v", obs, err)
	}
	// As in the async connector, the SDK only updates its own copy.
	created := u.DeepCopy()
	if _, err := ext.Create(ctx, created); err != nil {
		t.Fatal(err)
	}
	if meta.GetExternalName(created) != userID {
		t.Fatal("SDK did not set the name on create")
	}
	meta.SetExternalCreateSucceeded(u, time.Now())
	if err := managed.NewRetryingCriticalAnnotationUpdater(c).UpdateCriticalAnnotations(ctx, u); err != nil {
		t.Fatal(err)
	}

	observe := func() error {
		current := &users.User{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(u), current); err != nil {
			t.Fatal(err)
		}
		if patches == 1 && (current.GetID() != userID || meta.GetExternalName(current) != "") {
			t.Fatal("expected persisted status ID without external name after failed write")
		}
		obs, err := connectUser(ctx, t, c, current, &id).Observe(ctx, current)
		if err != nil || !obs.ResourceExists || current.GetID() != userID || meta.GetExternalName(current) != userID {
			t.Fatalf("observe: %+v, %v, ID %q", obs, err, current.GetID())
		}
		// Without LateInitialize, the reconciler only writes status.
		return c.Status().Update(ctx, current)
	}
	r := &roles.Roles{}
	r.Spec.ForProvider.UserIDRef = &xpv2.Reference{Name: u.Name}
	if err := observe(); !errors.Is(err, failed) {
		t.Fatalf("expected failed repair, got %v", err)
	}
	if err := r.ResolveReferences(ctx, c); err == nil || !strings.Contains(err.Error(), "referenced field was empty") {
		t.Fatalf("expected empty user reference before repair, got %v", err)
	}
	if err := observe(); err != nil {
		t.Fatal(err)
	}
	if err := r.ResolveReferences(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := r.Spec.ForProvider.UserID; got == nil || *got != userID {
		t.Fatalf("unexpected resolved user ID: %v", got)
	}
	if err := observe(); err != nil {
		t.Fatal(err)
	}
	if patches != 2 {
		t.Fatalf("got %d patches, want one failure and one repair", patches)
	}
}

func TestPreserveStoredName(t *testing.T) {
	s := runtime.NewScheme()
	if err := users.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	u := &users.User{}
	u.Name = "imported"
	meta.SetExternalName(u, "explicit")
	c := &kubeClient{fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(u).WithObjects(u).Build()}
	ctx := t.Context()
	key := client.ObjectKeyFromObject(u)
	if err := c.Get(ctx, key, u); err != nil {
		t.Fatal(err)
	}
	meta.SetExternalName(u, userID)
	u.Status.AtProvider.ID = new(userID)
	if err := c.Status().Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	stored := &users.User{}
	if err := c.Get(ctx, key, stored); err != nil {
		t.Fatal(err)
	}
	if got := meta.GetExternalName(stored); got != "explicit" {
		t.Fatalf("overwrote existing name with %q", got)
	}
}
