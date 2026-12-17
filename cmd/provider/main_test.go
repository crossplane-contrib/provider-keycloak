package main

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"

	apisCluster "github.com/crossplane-contrib/provider-keycloak/apis/cluster"
	apisNamespaced "github.com/crossplane-contrib/provider-keycloak/apis/namespaced"
)

func TestProviderGroups(t *testing.T) {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{apisCluster.AddToScheme, apisNamespaced.AddToScheme, apiextensionsv1.AddToScheme, corev1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}

	got := providerGroups(s, "keycloak.crossplane.io", "keycloak.m.crossplane.io")

	// Every group the provider serves must open the CRD gate, otherwise the
	// controllers of its kinds never start.
	for gvk := range s.AllKnownTypes() {
		provider := gvk.Group != "" && gvk.Group != apiextensionsv1.GroupName
		if provider != slices.Contains(got, gvk.Group) {
			t.Errorf("providerGroups() included=%t for group %q, want %t", !provider, gvk.Group, provider)
		}
	}
	for _, g := range []string{"realm.keycloak.crossplane.io", "realm.keycloak.m.crossplane.io"} {
		if !slices.Contains(got, g) {
			t.Errorf("providerGroups() is missing %q", g)
		}
	}
}
