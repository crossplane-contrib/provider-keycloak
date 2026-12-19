package lookup

import (
	"context"
	"fmt"
	"strconv"
	"sync"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/keycloak/terraform-provider-keycloak/keycloak"

	"github.com/crossplane-contrib/provider-keycloak/internal/keycloaksession"
)

// Component is a generic keycloak data model
// This needs to be removed in the future. See comments on GetComponents method
type Component struct {
	Id           string              `json:"id,omitempty"`
	Name         string              `json:"name"`
	ProviderId   string              `json:"providerId"`
	ProviderType string              `json:"providerType"`
	ParentId     string              `json:"parentId"`
	Config       map[string][]string `json:"config"`
}

// cachedKeycloakClient holds a cached *keycloak.KeycloakClient alongside
// the configuration that produced it, for logout on shutdown.
type cachedKeycloakClient struct {
	client *keycloak.KeycloakClient
	config map[string]any
}

// keycloakClientCache caches *keycloak.KeycloakClient instances keyed
// by a SHA-256 hash of the provider configuration to avoid creating a
// new login session on every lookup call.
var (
	keycloakClientCache   sync.Map // map[string]*cachedKeycloakClient
	keycloakClientCacheMu sync.Mutex
)

// lookupClientMu holds a per-configuration mutex that serializes access to the
// shared lookup client, which is not safe for concurrent use.
var lookupClientMu sync.Map // map[string]*sync.Mutex

// lockForLookupConfig locks the per-configuration lookup mutex and returns its
// unlock function.
func lockForLookupConfig(terraformProviderConfig map[string]any) func() {
	c := terraformProviderConfig["configuration"].(terraform.ProviderConfiguration)
	key := keycloaksession.ConfigCacheKey(c)
	v, _ := lookupClientMu.LoadOrStore(key, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// newKeycloakClient creates a new keycloak client based on the settings in the provider configuration
// (This can be removed once this issue is resolved: https://github.com/crossplane/upjet/issues/464)
func newKeycloakClient(ctx context.Context, terraformProviderConfig map[string]any) (*keycloak.KeycloakClient, error) {
	c := terraformProviderConfig["configuration"].(terraform.ProviderConfiguration)

	cacheKey := keycloaksession.ConfigCacheKey(c)
	if cached, ok := keycloakClientCache.Load(cacheKey); ok {
		return cached.(*cachedKeycloakClient).client, nil
	}

	// Not cached yet – create under a mutex so concurrent lookup calls
	// for the same configuration only log in once.
	keycloakClientCacheMu.Lock()
	defer keycloakClientCacheMu.Unlock()
	if cached, ok := keycloakClientCache.Load(cacheKey); ok {
		return cached.(*cachedKeycloakClient).client, nil
	}

	url := tryGetString(c, "url", "")
	basePath := tryGetString(c, "base_path", "")
	adminUrl := tryGetString(c, "admin_url", "")
	clientID := tryGetString(c, "client_id", "")
	clientSecret := tryGetString(c, "client_secret", "")
	username := tryGetString(c, "username", "")
	password := tryGetString(c, "password", "")
	accessToken := tryGetString(c, "access_token", "")
	realm := tryGetString(c, "realm", "master")
	jwtSigningAlg := tryGetString(c, "jwt_signing_alg", "RS256")
	jwtSigningKey := tryGetString(c, "jwt_signing_key", "")
	jwtToken := tryGetString(c, "jwt_token", "")
	jwtTokenFile := tryGetString(c, "jwt_token_file", "")
	initialLogin := tryGetBool(c, "initial_login", true)
	clientTimeout := tryGetInt(c, "client_timeout", 15)
	tlsInsecureSkipVerify := tryGetBool(c, "tls_insecure_skip_verify", false)
	rootCaCertificate := tryGetString(c, "root_ca_certificate", "")
	tlsClientCert := tryGetString(c, "tls_client_certificate", "")
	tlsClientPrivateKey := tryGetString(c, "tls_client_private_key", "")
	redHatSSO := tryGetBool(c, "red_hat_sso", false)
	additionalHeaders := tryGetMap(c, "additional_headers")
	keycloakVersion := tryGetString(c, "keycloak_version", "")
	userAgent := "Crossplane Keycloak Provider"

	keycloakClient, err := keycloak.NewKeycloakClient(
		ctx,
		url,
		basePath,
		adminUrl,
		clientID,
		clientSecret,
		realm,
		username,
		password,
		accessToken,
		jwtSigningAlg,
		jwtSigningKey,
		jwtToken,
		jwtTokenFile,
		initialLogin,
		clientTimeout,
		rootCaCertificate,
		tlsInsecureSkipVerify,
		tlsClientCert,
		tlsClientPrivateKey,
		userAgent,
		redHatSSO,
		additionalHeaders,
		keycloakVersion)
	if err != nil {
		return nil, err
	}
	// Store only the fields needed for logout to reduce sensitive
	// credential exposure in process memory.
	keycloakClientCache.Store(cacheKey, &cachedKeycloakClient{
		client: keycloakClient,
		config: keycloaksession.LogoutConfig(c),
	})
	return keycloakClient, nil
}

func tryGetString(m map[string]any, key string, defaultValue string) string {
	value, ok := m[key]
	if ok {
		return value.(string)
	}
	return defaultValue
}

func tryGetBool(m map[string]any, key string, defaultValue bool) bool {
	if value, ok := m[key]; ok {
		switch v := value.(type) {
		case bool:
			return v
		case string:
			if parsed, err := strconv.ParseBool(v); err == nil {
				return parsed
			}
		}
	}
	return defaultValue
}

func tryGetInt(m map[string]any, key string, defaultValue int) int {
	if value, ok := m[key]; ok {
		switch v := value.(type) {
		case int:
			return v
		case float64:
			return int(v)
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return defaultValue
}

func tryGetMap(m map[string]any, key string) map[string]string {
	value, ok := m[key]
	result := make(map[string]string)
	if ok {
		for k, v := range value.(map[string]interface{}) {
			result[k] = v.(string)
		}
	}
	return result
}

// GetComponentId returns the components id of the specified realm, type, parent, providerId and name
func GetComponentId(kcClient *keycloak.KeycloakClient, ctx context.Context, realmId string, typ, parent, providerId, name *string) (string, error) {
	found, err := GetComponent(kcClient, ctx, realmId, typ, parent, providerId, name)
	if err != nil {
		return "", err
	}

	if found == nil {
		return "", nil
	}

	return found.Id, nil
}

// GetComponent returns the component of the specified realm, type, parent, providerId and name
func GetComponent(kcClient *keycloak.KeycloakClient, ctx context.Context, realmId string, typ, parent, providerId, name *string) (*Component, error) {
	components, err := GetComponents(kcClient, ctx, realmId, typ, parent, name)
	if err != nil {
		return nil, err
	}

	if providerId == nil {
		return nil, errors.New("providerId not set")
	}

	filtered := Filter(components, func(component *Component) bool {
		return component.ProviderId == *providerId
	})

	if len(filtered) == 0 {
		return nil, nil
	}

	// Currently the Keycloak API allows to add multiple Components with the SAME name
	// If this is the case an error would be thrown here
	if len(filtered) > 1 {
		return nil, errors.New("Too many resources found, which match the identifying parameters. Expected 0 or 1, but was " + strconv.Itoa(len(filtered)))
	}

	return filtered[0], nil
}

// GetComponents returns the components of the specified realm, type and name
// This needs to be removed in the future.
// We need to clarify with terraform-provider-keycloak maintainers if we could add a GetComponents method
// Currently we need this i.e. because there is no method to list all RealmKeystoreRsa
// or to get the RealmKeystoreRsa by name
func GetComponents(kcClient *keycloak.KeycloakClient, ctx context.Context, realmId string, typ, parent, name *string) ([]*Component, error) {
	params := make(map[string]string)
	if typ != nil {
		params["type"] = *typ
	}

	if name != nil {
		params["name"] = *name
	}

	if parent != nil {
		params["parent"] = *parent
	}

	var components []*Component

	err := keycloakClientGet(kcClient, ctx, fmt.Sprintf("/realms/%s/components", realmId), &components, params)
	if err != nil {
		return nil, err
	}

	return components, nil
}

type GenericProtocolMappers struct {
	ProtocolMappers []*keycloak.GenericProtocolMapper
}

// GetGenericProtocolMappers returns the protocol mappers of the specified realm, clientId or clientScopeId
// We need to clarify with terraform-provider-keycloak maintainers if we could add a GetGenericProtocolMappers method
func GetGenericProtocolMappers(kcClient *keycloak.KeycloakClient, ctx context.Context, realmId string, clientId string, clientScopeId string) (*GenericProtocolMappers, error) {
	var genericProtocolMappers GenericProtocolMappers
	var typ string
	var id string

	if clientId == "" && clientScopeId == "" {
		return nil, errors.New("either clientId or clientScopeId must be present, but both are empty")
	}

	if clientId != "" && clientScopeId != "" {
		return nil, errors.New("either clientId or clientScopeId must be present, but both are not empty")
	}

	if clientId != "" {
		typ = "clients"
		id = clientId
	}

	if clientScopeId != "" {
		typ = "client-scopes"
		id = clientScopeId
	}

	err := keycloakClientGet(kcClient, ctx, fmt.Sprintf("/realms/%s/%s/%s", realmId, typ, id), &genericProtocolMappers, nil)
	if err != nil {
		return nil, err
	}

	for _, protocolMapper := range genericProtocolMappers.ProtocolMappers {
		protocolMapper.RealmId = realmId
		if clientId != "" {
			protocolMapper.ClientId = clientId
		}
		if clientScopeId != "" {
			protocolMapper.ClientId = clientScopeId
		}
	}

	return &genericProtocolMappers, nil
}

// CleanupLookupSessions logs out all cached lookup Keycloak sessions.
// It should be called during graceful shutdown.
func CleanupLookupSessions(ctx context.Context) {
	keycloakClientCache.Range(func(key, value any) bool {
		entry := value.(*cachedKeycloakClient)
		keycloaksession.LogoutSession(ctx, entry.config, entry.client)
		keycloaksession.ForgetToken(entry.client)
		keycloakClientCache.Delete(key)
		return true
	})
}
