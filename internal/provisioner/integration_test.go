//go:build integration

package provisioner_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"keycloak-provisioner/internal/client"
	"keycloak-provisioner/internal/compat"
	"keycloak-provisioner/internal/config"
	"keycloak-provisioner/internal/provisioner"

	keycloak "github.com/stillya/testcontainers-keycloak"
	"github.com/testcontainers/testcontainers-go"
)

// keycloakImage is the version these tests target. 26.2+ is required for
// Standard Token Exchange (RFC 8693), 26+ for Organizations, and 26.6+ for
// organization groups, so 26.6 is the supported floor.
const keycloakImage = "keycloak/keycloak:26.6"

// keycloakCurrentImage is the newest release the docker-compose stack runs.
// Tests for behaviour that changed after the floor run against both; see
// forEachKeycloak.
const keycloakCurrentImage = "keycloak/keycloak:26.8"

// The suite shares one Keycloak across every test that targets the supported
// version. Starting a container per test cost roughly ten seconds each and
// pushed the package past the ten-minute test timeout in CI, as well as
// straining the Docker daemon enough to produce spurious readiness failures.
//
// Sharing is safe because each test provisions its own uniquely named realm.
// The one piece of genuinely global state is the master realm, so a test that
// changes it has to put it back — see TestIntegrationSslRequired.
//
// Startup is lazy so a unit-test-only run under the integration build tag does
// not pay for a container it never uses; TestMain does the teardown.
var (
	sharedOnce   sync.Once
	sharedClient *client.Client
	// sharedBaseURL is the shared container's auth server URL. A test that
	// authenticates as an end user needs the token endpoint directly, and the
	// admin client does not expose it. Only the shared container sets this —
	// setupKeycloakVersion starts a throwaway one and must not clobber it.
	sharedBaseURL   string
	sharedTerminate func()
	sharedErr       error

	// The current release's container, shared the same way and started on
	// first use by forEachKeycloak.
	currentOnce      sync.Once
	currentClient    *client.Client
	currentTerminate func()
	currentErr       error
)

func TestMain(m *testing.M) {
	code := m.Run()

	if sharedTerminate != nil {
		sharedTerminate()
	}
	if currentTerminate != nil {
		currentTerminate()
	}

	os.Exit(code)
}

// setupKeycloak returns the Keycloak shared by the whole suite. The returned
// function is a no-op: the container outlives the test, and TestMain tears it
// down. It keeps the call signature that per-test containers used.
func setupKeycloak(t *testing.T) (*client.Client, func()) {
	t.Helper()

	sharedOnce.Do(func() {
		sharedClient, sharedBaseURL, sharedTerminate, sharedErr = startKeycloak(keycloakImage)
	})

	if sharedErr != nil {
		t.Fatalf("failed to start the shared keycloak container: %v", sharedErr)
	}

	return sharedClient, func() {}
}

// forEachKeycloak runs fn as a subtest against the supported floor and the
// current release, for settings whose behaviour differs between them. Both
// containers are shared across the suite, so each test still needs realms
// of its own.
func forEachKeycloak(t *testing.T, fn func(t *testing.T, kc *client.Client)) {
	t.Helper()

	t.Run("floor", func(t *testing.T) {
		kc, _ := setupKeycloak(t)
		fn(t, kc)
	})

	t.Run("current", func(t *testing.T) {
		currentOnce.Do(func() {
			currentClient, _, currentTerminate, currentErr = startKeycloak(keycloakCurrentImage)
		})
		if currentErr != nil {
			t.Fatalf("failed to start the %s container: %v", keycloakCurrentImage, currentErr)
		}

		fn(t, currentClient)
	})
}

// setupKeycloakVersion starts a container of its own, for a test that needs a
// release other than the supported floor. Prefer setupKeycloak; this exists
// only for version-specific behaviour.
func setupKeycloakVersion(t *testing.T, image string) (*client.Client, func()) {
	t.Helper()

	kc, _, terminate, err := startKeycloak(image)
	if err != nil {
		t.Fatalf("failed to start keycloak container: %v", err)
	}

	return kc, terminate
}

// setupKeycloakWithFeatures starts a container of its own with extra server
// features enabled.
//
// It cannot share the suite's container: several of these features are not
// additive. Enabling admin-fine-grained-authz:v1 switches
// ADMIN_FINE_GRAINED_AUTHZ_V2 off, which would move every other test in the
// package onto the deprecated permission model.
func setupKeycloakWithFeatures(t *testing.T, features string) (*client.Client, func()) {
	t.Helper()

	kc, _, terminate, err := startKeycloak(keycloakImage, testcontainers.WithEnv(map[string]string{
		"KC_FEATURES": features,
	}))
	if err != nil {
		t.Fatalf("failed to start keycloak container with features %q: %v", features, err)
	}

	return kc, terminate
}

func startKeycloak(image string, customizers ...testcontainers.ContainerCustomizer) (*client.Client, string, func(), error) {
	ctx := context.Background()

	opts := append([]testcontainers.ContainerCustomizer{
		keycloak.WithAdminUsername("admin"),
		keycloak.WithAdminPassword("admin"),
	}, customizers...)

	kcContainer, err := keycloak.Run(ctx, image, opts...)
	if err != nil {
		return nil, "", nil, fmt.Errorf("starting keycloak container: %w", err)
	}

	// Keycloak defaults master realm sslRequired=EXTERNAL, which blocks
	// token requests over HTTP from outside the container (Docker bridge).
	// Use kcadm.sh inside the container (where localhost is allowed) to
	// disable SSL so our HTTP-based client can authenticate.
	exitCode, _, err := kcContainer.Exec(ctx, []string{
		"/opt/keycloak/bin/kcadm.sh", "update", "realms/master",
		"-s", "sslRequired=NONE",
		"--server", "http://localhost:8080",
		"--realm", "master",
		"--user", "admin",
		"--password", "admin",
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("disabling SSL on master realm: %w", err)
	}
	// Exec reports a non-zero status without returning an error, so this is a
	// separate case: wrapping a nil err with %w would render "%!w(<nil>)".
	if exitCode != 0 {
		return nil, "", nil, fmt.Errorf("disabling SSL on master realm: kcadm exited %d", exitCode)
	}

	baseURL, err := kcContainer.GetAuthServerURL(ctx)
	if err != nil {
		return nil, "", nil, fmt.Errorf("getting auth server URL: %w", err)
	}

	kc := client.New(baseURL, "admin", "admin")
	if err := kc.Connect(ctx); err != nil {
		return nil, "", nil, fmt.Errorf("connecting to keycloak: %w", err)
	}

	terminate := func() {
		if err := testcontainers.TerminateContainer(kcContainer); err != nil {
			log.Printf("failed to terminate container: %v", err)
		}
	}

	return kc, baseURL, terminate, nil
}

func writeTestConfig(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIntegrationFullProvisioning(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "test-realm"
    displayName: "Test Realm"
    enabled: true
    loginWithEmailAllowed: false  # Keycloak defaults this to true
    bruteForceProtected: true     # Keycloak defaults this to false
    clients:
      - clientId: "test-app"
        secret: "test-secret"
        enabled: true
        publicClient: false
        protocol: "openid-connect"
        redirectUris:
          - "https://example.com/*"
        protocolMappers:
          - name: "audience-mapper"
            protocol: "openid-connect"
            protocolMapper: "oidc-audience-mapper"
            config:
              "included.client.audience": "test-app"
              "id.token.claim": "true"
              "access.token.claim": "true"
        clientRoles:
          - name: "admin"
            description: "Administrator"
          - name: "user"
            description: "Regular user"
    roles:
      - name: "app-admin"
        description: "Application administrator"
      - name: "app-user"
        description: "Application user"
    groups:
      - name: "engineering"
        attributes:
          department: ["engineering"]
        realmRoles: ["app-admin"]
        clientRoles:
          test-app: ["admin"]
        subGroups:
          - name: "backend"
    users:
      - username: "dev-user"
        enabled: true
        groups:
          - "engineering"
          - "/engineering/backend"
          - "does-not-exist"  # missing group: warned and skipped, must not fail the run
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	ctx := context.Background()

	// First run
	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("first provisioning run failed: %v", err)
	}

	// Verify realm exists
	realm, err := kc.GetRealm(ctx, "test-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm == nil {
		t.Fatal("realm not found after provisioning")
	}
	if realm["displayName"] != "Test Realm" {
		t.Errorf("expected displayName 'Test Realm', got %v", realm["displayName"])
	}
	if realm["loginWithEmailAllowed"] != false {
		t.Errorf("expected loginWithEmailAllowed false, got %v", realm["loginWithEmailAllowed"])
	}
	if realm["bruteForceProtected"] != true {
		t.Errorf("expected bruteForceProtected true, got %v", realm["bruteForceProtected"])
	}

	// Verify client exists
	clients, err := kc.GetClients(ctx, "test-realm", "test-app")
	if err != nil {
		t.Fatalf("getting clients: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client not found after provisioning")
	}

	// Verify realm roles
	role, err := kc.GetRealmRole(ctx, "test-realm", "app-admin")
	if err != nil {
		t.Fatalf("getting realm role: %v", err)
	}
	if role == nil {
		t.Error("realm role 'app-admin' not found")
	}

	// Verify client roles
	clientUUID, ok := clients[0]["id"].(string)
	if !ok {
		t.Fatal("expected client 'id' to be a string")
	}
	clientRole, err := kc.GetClientRole(ctx, "test-realm", clientUUID, "admin")
	if err != nil {
		t.Fatalf("getting client role: %v", err)
	}
	if clientRole == nil {
		t.Error("client role 'admin' not found")
	}

	// Verify protocol mappers
	mappers, err := kc.GetProtocolMappers(ctx, "test-realm", client.MapperContainerClients, clientUUID)
	if err != nil {
		t.Fatalf("getting protocol mappers: %v", err)
	}
	found := false
	for _, m := range mappers {
		if m["name"] == "audience-mapper" {
			found = true
			break
		}
	}
	if !found {
		t.Error("protocol mapper 'audience-mapper' not found")
	}

	// Verify group exists with its attribute
	groups, err := kc.GetGroups(ctx, "test-realm", "", "engineering")
	if err != nil {
		t.Fatalf("getting groups: %v", err)
	}
	if len(groups) == 0 {
		t.Fatal("group 'engineering' not found after provisioning")
	}
	groupUUID, ok := groups[0]["id"].(string)
	if !ok {
		t.Fatal("expected group 'id' to be a string")
	}

	// The group list returns a brief representation; fetch the full group for attributes.
	fullGroup, err := kc.GetGroup(ctx, "test-realm", groupUUID)
	if err != nil {
		t.Fatalf("getting full group: %v", err)
	}
	if attrs, ok := fullGroup["attributes"].(map[string]any); ok {
		if dept, ok := attrs["department"].([]any); !ok || len(dept) == 0 || dept[0] != "engineering" {
			t.Errorf("expected group attribute department=[engineering], got %v", attrs["department"])
		}
	} else {
		t.Error("expected group to have attributes")
	}

	// Verify subgroup exists
	subGroups, err := kc.GetGroups(ctx, "test-realm", groupUUID, "backend")
	if err != nil {
		t.Fatalf("getting subgroups: %v", err)
	}
	foundSub := false
	for _, sg := range subGroups {
		if sg["name"] == "backend" {
			foundSub = true
			break
		}
	}
	if !foundSub {
		t.Error("subgroup 'backend' not found")
	}

	// Verify realm role mapping
	realmMappings, err := kc.GetRealmRoleMappings(ctx, "test-realm", client.RoleSubjectGroups, groupUUID)
	if err != nil {
		t.Fatalf("getting group realm role mappings: %v", err)
	}
	foundRealmRole := false
	for _, m := range realmMappings {
		if m["name"] == "app-admin" {
			foundRealmRole = true
			break
		}
	}
	if !foundRealmRole {
		t.Error("realm role 'app-admin' not mapped to group 'engineering'")
	}

	// Verify client role mapping
	clientMappings, err := kc.GetClientRoleMappings(ctx, "test-realm", client.RoleSubjectGroups, groupUUID, clientUUID)
	if err != nil {
		t.Fatalf("getting group client role mappings: %v", err)
	}
	foundClientRole := false
	for _, m := range clientMappings {
		if m["name"] == "admin" {
			foundClientRole = true
			break
		}
	}
	if !foundClientRole {
		t.Error("client role 'admin' not mapped to group 'engineering'")
	}

	// Verify user group memberships (missing group was skipped with a warning)
	users, err := kc.GetUsers(ctx, "test-realm", "dev-user")
	if err != nil {
		t.Fatalf("getting users: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("expected 1 user, got %d", len(users))
	}
	userUUID, ok := users[0]["id"].(string)
	if !ok {
		t.Fatal("expected user 'id' to be a string")
	}
	memberships, err := kc.GetUserGroups(ctx, "test-realm", userUUID)
	if err != nil {
		t.Fatalf("getting user groups: %v", err)
	}
	memberPaths := make(map[string]bool, len(memberships))
	for _, g := range memberships {
		if path, ok := g["path"].(string); ok {
			memberPaths[path] = true
		}
	}
	if !memberPaths["/engineering"] {
		t.Error("user 'dev-user' is not a member of group '/engineering'")
	}
	if !memberPaths["/engineering/backend"] {
		t.Error("user 'dev-user' is not a member of group '/engineering/backend'")
	}
	if len(memberPaths) != 2 {
		t.Errorf("expected exactly 2 group memberships, got %v", memberPaths)
	}
}

func TestIntegrationIdempotency(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "idempotent-realm"
    enabled: true
    clients:
      - clientId: "idempotent-app"
        enabled: true
    roles:
      - name: "test-role"
    groups:
      - name: "idempotent-group"
        realmRoles: ["test-role"]
        subGroups:
          - name: "idempotent-subgroup"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// First run
	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Second run (idempotent)
	p2 := provisioner.New(kc, cfg)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("second (idempotent) run: %v", err)
	}

	// After two runs, group state must be stable — no duplicate top-level group,
	// subgroup, or realm-role mapping. This exercises the create/skip idempotency
	// of ensureGroup, its subgroup recursion, and the additive role-mapping diff.
	groups, err := kc.GetGroups(ctx, "idempotent-realm", "", "idempotent-group")
	if err != nil {
		t.Fatalf("getting groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("expected exactly 1 top-level group after two runs, got %d", len(groups))
	}
	groupUUID, ok := groups[0]["id"].(string)
	if !ok {
		t.Fatal("expected group 'id' to be a string")
	}

	subGroups, err := kc.GetGroups(ctx, "idempotent-realm", groupUUID, "idempotent-subgroup")
	if err != nil {
		t.Fatalf("getting subgroups: %v", err)
	}
	subCount := 0
	for _, sg := range subGroups {
		if sg["name"] == "idempotent-subgroup" {
			subCount++
		}
	}
	if subCount != 1 {
		t.Errorf("expected exactly 1 'idempotent-subgroup' after two runs, got %d", subCount)
	}

	mappings, err := kc.GetRealmRoleMappings(ctx, "idempotent-realm", client.RoleSubjectGroups, groupUUID)
	if err != nil {
		t.Fatalf("getting group realm role mappings: %v", err)
	}
	roleCount := 0
	for _, m := range mappings {
		if m["name"] == "test-role" {
			roleCount++
		}
	}
	if roleCount != 1 {
		t.Errorf("expected 'test-role' mapped exactly once after two runs, got %d", roleCount)
	}
}

func TestIntegrationEmptyConfig(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	cfgPath := writeTestConfig(t, "{}")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("empty config should succeed: %v", err)
	}
}

func TestIntegrationUpdatePath(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	// First run: create resources
	initialYAML := `
realms:
  - realm: "update-realm"
    displayName: "Original Name"
    enabled: true
    clients:
      - clientId: "update-app"
        secret: "secret-v1"
        enabled: true
        protocol: "openid-connect"
        protocolMappers:
          - name: "aud-mapper"
            protocol: "openid-connect"
            protocolMapper: "oidc-audience-mapper"
            config:
              "included.client.audience": "update-app"
              "access.token.claim": "false"
        clientRoles:
          - name: "editor"
            description: "Original editor"
    roles:
      - name: "realm-editor"
        description: "Original realm editor"
`
	cfgPath := writeTestConfig(t, initialYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("initial run: %v", err)
	}

	// Second run: update resources
	updatedYAML := `
realms:
  - realm: "update-realm"
    displayName: "Updated Name"
    enabled: true
    clients:
      - clientId: "update-app"
        secret: "secret-v2"
        enabled: true
        protocol: "openid-connect"
        protocolMappers:
          - name: "aud-mapper"
            protocol: "openid-connect"
            protocolMapper: "oidc-audience-mapper"
            config:
              "included.client.audience": "update-app"
              "access.token.claim": "true"
        clientRoles:
          - name: "editor"
            description: "Updated editor"
    roles:
      - name: "realm-editor"
        description: "Updated realm editor"
`
	cfgPath2 := writeTestConfig(t, updatedYAML)
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatal(err)
	}

	p2 := provisioner.New(kc, cfg2)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("update run: %v", err)
	}

	// Verify realm was updated
	realm, err := kc.GetRealm(ctx, "update-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm["displayName"] != "Updated Name" {
		t.Errorf("expected displayName 'Updated Name', got %v", realm["displayName"])
	}

	// Verify realm role was updated
	role, err := kc.GetRealmRole(ctx, "update-realm", "realm-editor")
	if err != nil {
		t.Fatalf("getting realm role: %v", err)
	}
	if role["description"] != "Updated realm editor" {
		t.Errorf("expected description 'Updated realm editor', got %v", role["description"])
	}

	// Verify client role was updated
	clients, err := kc.GetClients(ctx, "update-realm", "update-app")
	if err != nil {
		t.Fatalf("getting clients: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client not found")
	}
	clientUUID, ok := clients[0]["id"].(string)
	if !ok {
		t.Fatal("expected client 'id' to be a string")
	}

	clientRole, err := kc.GetClientRole(ctx, "update-realm", clientUUID, "editor")
	if err != nil {
		t.Fatalf("getting client role: %v", err)
	}
	if clientRole["description"] != "Updated editor" {
		t.Errorf("expected description 'Updated editor', got %v", clientRole["description"])
	}

	// Verify protocol mapper was updated
	mappers, err := kc.GetProtocolMappers(ctx, "update-realm", client.MapperContainerClients, clientUUID)
	if err != nil {
		t.Fatalf("getting protocol mappers: %v", err)
	}
	for _, m := range mappers {
		if m["name"] == "aud-mapper" {
			cfg, ok := m["config"].(map[string]any)
			if !ok {
				t.Fatal("expected mapper config to be a map")
			}
			if cfg["access.token.claim"] != "true" {
				t.Errorf("expected access.token.claim 'true', got %v", cfg["access.token.claim"])
			}
			return
		}
	}
	t.Error("protocol mapper 'aud-mapper' not found after update")
}

func TestIntegrationCreateStrategy(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	// First run: create resources with default strategy
	initialYAML := `
realms:
  - realm: "strategy-realm"
    displayName: "Original"
    enabled: true
    clients:
      - clientId: "strategy-app"
        enabled: true
        protocol: "openid-connect"
        clientRoles:
          - name: "viewer"
            description: "Original viewer"
    roles:
      - name: "strategy-role"
        description: "Original role"
`
	cfgPath := writeTestConfig(t, initialYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("initial run: %v", err)
	}

	// Second run: strategy=create should skip existing resources
	createYAML := `
strategy: "create"
realms:
  - realm: "strategy-realm"
    displayName: "Should Not Change"
    enabled: true
    clients:
      - clientId: "strategy-app"
        enabled: true
        protocol: "openid-connect"
        clientRoles:
          - name: "viewer"
            description: "Should not change"
    roles:
      - name: "strategy-role"
        description: "Should not change"
`
	cfgPath2 := writeTestConfig(t, createYAML)
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatal(err)
	}

	p2 := provisioner.New(kc, cfg2)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("create-strategy run: %v", err)
	}

	// Verify realm was NOT updated
	realm, err := kc.GetRealm(ctx, "strategy-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm["displayName"] != "Original" {
		t.Errorf("expected displayName to stay 'Original', got %v", realm["displayName"])
	}

	// Verify realm role was NOT updated
	role, err := kc.GetRealmRole(ctx, "strategy-realm", "strategy-role")
	if err != nil {
		t.Fatalf("getting realm role: %v", err)
	}
	if role["description"] != "Original role" {
		t.Errorf("expected description to stay 'Original role', got %v", role["description"])
	}

	// Verify client role was NOT updated
	clients, err := kc.GetClients(ctx, "strategy-realm", "strategy-app")
	if err != nil {
		t.Fatalf("getting clients: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client not found")
	}
	clientUUID, ok := clients[0]["id"].(string)
	if !ok {
		t.Fatal("expected client 'id' to be a string")
	}

	clientRole, err := kc.GetClientRole(ctx, "strategy-realm", clientUUID, "viewer")
	if err != nil {
		t.Fatalf("getting client role: %v", err)
	}
	if clientRole["description"] != "Original viewer" {
		t.Errorf("expected description to stay 'Original viewer', got %v", clientRole["description"])
	}
}

func TestIntegrationMultipleClients(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	configYAML := `
realms:
  - realm: "multi-client-realm"
    enabled: true
    clients:
      - clientId: "frontend-app"
        enabled: true
        publicClient: true
        protocol: "openid-connect"
        redirectUris:
          - "http://localhost:3000/*"
        clientRoles:
          - name: "user"
      - clientId: "backend-api"
        enabled: true
        publicClient: false
        protocol: "openid-connect"
        secret: "backend-secret"
        serviceAccountsEnabled: true
        clientRoles:
          - name: "service"
            description: "Service account role"
        protocolMappers:
          - name: "backend-audience"
            protocol: "openid-connect"
            protocolMapper: "oidc-audience-mapper"
            config:
              "included.client.audience": "backend-api"
              "access.token.claim": "true"
      - clientId: "admin-cli-ext"
        enabled: true
        protocol: "openid-connect"
        bearerOnly: true
    roles:
      - name: "global-admin"
        description: "Global admin across all clients"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("provisioning: %v", err)
	}

	// Verify all three clients exist
	for _, clientID := range []string{"frontend-app", "backend-api", "admin-cli-ext"} {
		clients, err := kc.GetClients(ctx, "multi-client-realm", clientID)
		if err != nil {
			t.Fatalf("getting client %s: %v", clientID, err)
		}
		if len(clients) == 0 {
			t.Errorf("client %s not found", clientID)
		}
	}

	// Verify backend-api has its protocol mapper and client role
	backendClients, err := kc.GetClients(ctx, "multi-client-realm", "backend-api")
	if err != nil {
		t.Fatalf("getting backend-api: %v", err)
	}
	backendUUID, ok := backendClients[0]["id"].(string)
	if !ok {
		t.Fatal("expected client 'id' to be a string")
	}

	mappers, err := kc.GetProtocolMappers(ctx, "multi-client-realm", client.MapperContainerClients, backendUUID)
	if err != nil {
		t.Fatalf("getting protocol mappers: %v", err)
	}
	found := false
	for _, m := range mappers {
		if m["name"] == "backend-audience" {
			found = true
			break
		}
	}
	if !found {
		t.Error("protocol mapper 'backend-audience' not found on backend-api")
	}

	serviceRole, err := kc.GetClientRole(ctx, "multi-client-realm", backendUUID, "service")
	if err != nil {
		t.Fatalf("getting client role: %v", err)
	}
	if serviceRole == nil {
		t.Error("client role 'service' not found on backend-api")
	}

	// Verify frontend-app has its client role
	frontendClients, err := kc.GetClients(ctx, "multi-client-realm", "frontend-app")
	if err != nil {
		t.Fatalf("getting frontend-app: %v", err)
	}
	frontendUUID, ok := frontendClients[0]["id"].(string)
	if !ok {
		t.Fatal("expected client 'id' to be a string")
	}

	userRole, err := kc.GetClientRole(ctx, "multi-client-realm", frontendUUID, "user")
	if err != nil {
		t.Fatalf("getting client role: %v", err)
	}
	if userRole == nil {
		t.Error("client role 'user' not found on frontend-app")
	}

	// Verify realm role
	globalAdmin, err := kc.GetRealmRole(ctx, "multi-client-realm", "global-admin")
	if err != nil {
		t.Fatalf("getting realm role: %v", err)
	}
	if globalAdmin == nil {
		t.Error("realm role 'global-admin' not found")
	}
}

func TestIntegrationRealmStrategyOverride(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	// First run: create two realms
	initialYAML := `
realms:
  - realm: "override-update"
    displayName: "Will Update"
    enabled: true
    roles:
      - name: "role-a"
        description: "Original A"
  - realm: "override-create"
    displayName: "Will Not Update"
    enabled: true
    roles:
      - name: "role-b"
        description: "Original B"
`
	cfgPath := writeTestConfig(t, initialYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("initial run: %v", err)
	}

	// Second run: global strategy=update, but one realm overrides to create
	overrideYAML := `
strategy: "update"
realms:
  - realm: "override-update"
    displayName: "Updated Name"
    enabled: true
    roles:
      - name: "role-a"
        description: "Updated A"
  - realm: "override-create"
    strategy: "create"
    displayName: "Should Stay Original"
    enabled: true
    roles:
      - name: "role-b"
        description: "Should Stay Original B"
`
	cfgPath2 := writeTestConfig(t, overrideYAML)
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatal(err)
	}

	p2 := provisioner.New(kc, cfg2)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("override run: %v", err)
	}

	// Verify the update realm was updated
	realm1, err := kc.GetRealm(ctx, "override-update")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm1["displayName"] != "Updated Name" {
		t.Errorf("expected 'Updated Name', got %v", realm1["displayName"])
	}

	role1, err := kc.GetRealmRole(ctx, "override-update", "role-a")
	if err != nil {
		t.Fatalf("getting role: %v", err)
	}
	if role1["description"] != "Updated A" {
		t.Errorf("expected 'Updated A', got %v", role1["description"])
	}

	// Verify the create realm was NOT updated
	realm2, err := kc.GetRealm(ctx, "override-create")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm2["displayName"] != "Will Not Update" {
		t.Errorf("expected 'Will Not Update', got %v", realm2["displayName"])
	}

	role2, err := kc.GetRealmRole(ctx, "override-create", "role-b")
	if err != nil {
		t.Fatalf("getting role: %v", err)
	}
	if role2["description"] != "Original B" {
		t.Errorf("expected 'Original B', got %v", role2["description"])
	}
}

func TestIntegrationSslRequired(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	// This test ends with master at sslRequired=external, which blocks token
	// requests over the Docker bridge and would break every test sharing this
	// container afterwards. Put it back.
	t.Cleanup(func() {
		if err := kc.UpdateRealm(ctx, "master", map[string]any{
			"realm":       "master",
			"sslRequired": "none",
		}); err != nil {
			t.Errorf("restoring master sslRequired: %v", err)
		}
	})

	// Test 1: Set sslRequired on a realm using lowercase config value
	configYAML := `
masterRealm:
  sslRequired: none
realms:
  - realm: "ssl-test-realm"
    enabled: true
    sslRequired: none
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// Verify normalization happened during Load (lowercase)
	if cfg.MasterRealm.SslRequired != "none" {
		t.Fatalf("expected config normalized to none, got %q", cfg.MasterRealm.SslRequired)
	}
	if cfg.Realms[0].SslRequired != "none" {
		t.Fatalf("expected config normalized to none, got %q", cfg.Realms[0].SslRequired)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("provisioning run failed: %v", err)
	}

	// Verify master realm sslRequired was set (Keycloak returns lowercase)
	master, err := kc.GetRealm(ctx, "master")
	if err != nil {
		t.Fatalf("getting master realm: %v", err)
	}
	if master["sslRequired"] != "none" {
		t.Errorf("expected master sslRequired=none, got %v", master["sslRequired"])
	}

	// Verify realm sslRequired was set
	realm, err := kc.GetRealm(ctx, "ssl-test-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm == nil {
		t.Fatal("realm not found after provisioning")
	}
	if realm["sslRequired"] != "none" {
		t.Errorf("expected sslRequired=none, got %v", realm["sslRequired"])
	}

	// Test 2: Idempotent re-run with same value should not error
	p2 := provisioner.New(kc, cfg)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("idempotent re-run failed: %v", err)
	}

	// Test 3: Change sslRequired to a different value
	configYAML2 := `
masterRealm:
  sslRequired: external
realms:
  - realm: "ssl-test-realm"
    enabled: true
    sslRequired: external
`
	cfgPath2 := writeTestConfig(t, configYAML2)
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatalf("failed to load updated config: %v", err)
	}

	p3 := provisioner.New(kc, cfg2)
	if err := p3.Run(ctx); err != nil {
		t.Fatalf("update run failed: %v", err)
	}

	master2, err := kc.GetRealm(ctx, "master")
	if err != nil {
		t.Fatalf("getting master realm: %v", err)
	}
	if master2["sslRequired"] != "external" {
		t.Errorf("expected master sslRequired=external, got %v", master2["sslRequired"])
	}

	realm2, err := kc.GetRealm(ctx, "ssl-test-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm2["sslRequired"] != "external" {
		t.Errorf("expected sslRequired=external, got %v", realm2["sslRequired"])
	}
}

func TestIntegrationCreateStrategyNewResourcesStillCreated(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	// First run: create realm with one client
	initialYAML := `
realms:
  - realm: "additive-realm"
    enabled: true
    clients:
      - clientId: "existing-app"
        enabled: true
        protocol: "openid-connect"
`
	cfgPath := writeTestConfig(t, initialYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p := provisioner.New(kc, cfg)
	if err := p.Run(ctx); err != nil {
		t.Fatalf("initial run: %v", err)
	}

	// Second run: strategy=create, add a new client and new role
	// Existing resources should be skipped, new ones should be created
	additiveYAML := `
strategy: "create"
realms:
  - realm: "additive-realm"
    enabled: true
    clients:
      - clientId: "existing-app"
        enabled: true
        protocol: "openid-connect"
      - clientId: "new-app"
        enabled: true
        protocol: "openid-connect"
    roles:
      - name: "new-role"
        description: "Brand new role"
`
	cfgPath2 := writeTestConfig(t, additiveYAML)
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatal(err)
	}

	p2 := provisioner.New(kc, cfg2)
	if err := p2.Run(ctx); err != nil {
		t.Fatalf("additive run: %v", err)
	}

	// Verify the new client was created
	newClients, err := kc.GetClients(ctx, "additive-realm", "new-app")
	if err != nil {
		t.Fatalf("getting new client: %v", err)
	}
	if len(newClients) == 0 {
		t.Error("new client 'new-app' should have been created even with strategy=create")
	}

	// Verify the new role was created
	newRole, err := kc.GetRealmRole(ctx, "additive-realm", "new-role")
	if err != nil {
		t.Fatalf("getting new role: %v", err)
	}
	if newRole == nil {
		t.Error("new role 'new-role' should have been created even with strategy=create")
	}
}

func TestIntegrationMasterRealmUserProvisioning(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
masterRealm:
  users:
    - username: "extra-master-admin"
      password: "secret-pw"
      enabled: true
      email: "extra@example.com"
      firstName: "Extra"
      lastName: "Admin"
      emailVerified: true
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning master user: %v", err)
	}

	users, err := kc.GetUsers(ctx, "master", "extra-master-admin")
	if err != nil {
		t.Fatalf("looking up master user: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("expected 1 master user, got %d", len(users))
	}
	if users[0]["email"] != "extra@example.com" {
		t.Errorf("unexpected email: %v", users[0]["email"])
	}
}

func TestIntegrationMissingRoleErrorsOnUserAssignment(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	// app-user references a realm role that is NOT defined in the config and
	// does not exist in Keycloak. This must surface as a clear error.
	configYAML := `
realms:
  - realm: "missing-role-realm"
    enabled: true
    users:
      - username: "broken-user"
        enabled: true
        roles:
          realm:
            - does-not-exist
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	err = provisioner.New(kc, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("expected provisioning error for non-existent role")
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("expected error to mention missing role, got: %v", err)
	}
}

func TestIntegrationStandardTokenExchange(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	configYAML := `
realms:
  - realm: "token-exchange-realm"
    enabled: true
    clients:
      - clientId: "exchange-service"
        enabled: true
        publicClient: false
        secret: "exchange-secret"
        protocol: "openid-connect"
        standardTokenExchangeEnabled: true
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// First run creates the client with token exchange enabled.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning run failed: %v", err)
	}

	assertTokenExchangeEnabled := func() {
		t.Helper()
		clients, err := kc.GetClients(ctx, "token-exchange-realm", "exchange-service")
		if err != nil {
			t.Fatalf("getting client: %v", err)
		}
		if len(clients) == 0 {
			t.Fatal("client not found after provisioning")
		}
		attrs, ok := clients[0]["attributes"].(map[string]any)
		if !ok {
			t.Fatalf("expected client attributes map, got %T", clients[0]["attributes"])
		}
		if attrs["standard.token.exchange.enabled"] != "true" {
			t.Errorf("expected standard.token.exchange.enabled=true, got %v", attrs["standard.token.exchange.enabled"])
		}
	}

	assertTokenExchangeEnabled()

	// Second run is idempotent and keeps the attribute set.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("idempotent re-run failed: %v", err)
	}
	assertTokenExchangeEnabled()
}

func TestIntegrationDryRunDoesNotMutate(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "dryrun-realm"
    displayName: "Dry Run"
    enabled: true
    clients:
      - clientId: "dryrun-app"
        enabled: true
    roles:
      - name: "dryrun-role"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	api := provisioner.NewDryRunAdapter(kc)
	if err := provisioner.New(api, cfg).Run(ctx); err != nil {
		t.Fatalf("dry-run: %v", err)
	}

	// Realm must NOT exist after dry-run.
	got, err := kc.GetRealm(ctx, "dryrun-realm")
	if err != nil {
		t.Fatalf("looking up realm: %v", err)
	}
	if got != nil {
		t.Errorf("dry-run created the realm — got %v", got)
	}
}

func TestIntegrationRealmAttributesMerge(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "attr-realm"
    enabled: true
    attributes:
      frontendUrl: "https://id.example.com"
    acrLoaMap:
      silver: 1
      gold: 2
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Simulate an external actor writing an attribute the config knows nothing
	// about, the way an operator or another tool would.
	realm, err := kc.GetRealm(ctx, "attr-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	attrs, ok := realm["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("expected attributes map, got %T", realm["attributes"])
	}
	attrs["setOutOfBand"] = "yes"
	if err := kc.UpdateRealm(ctx, "attr-realm", map[string]any{
		"realm":      "attr-realm",
		"attributes": attrs,
	}); err != nil {
		t.Fatalf("setting out-of-band attribute: %v", err)
	}

	// Re-running must not drop it.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	realm, err = kc.GetRealm(ctx, "attr-realm")
	if err != nil {
		t.Fatalf("getting realm after second run: %v", err)
	}
	attrs, ok = realm["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("expected attributes map, got %T", realm["attributes"])
	}

	if got := attrs["setOutOfBand"]; got != "yes" {
		t.Errorf("out-of-band attribute was clobbered, got %v", got)
	}
	if got := attrs["frontendUrl"]; got != "https://id.example.com" {
		t.Errorf("configured attribute missing, got %v", got)
	}
	if got := attrs["acr.loa.map"]; got != `{"gold":2,"silver":1}` {
		t.Errorf("unexpected acr.loa.map, got %v", got)
	}
}

func TestIntegrationClientAcrLoaMap(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "acr-realm"
    enabled: true
    clients:
      - clientId: "acr-app"
        enabled: true
        acrLoaMap:
          gold: 2
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	clients, err := kc.GetClients(ctx, "acr-realm", "acr-app")
	if err != nil {
		t.Fatalf("getting client: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client acr-app not found")
	}

	attrs, ok := clients[0]["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("expected attributes map, got %T", clients[0]["attributes"])
	}
	if got := attrs["acr.loa.map"]; got != `{"gold":2}` {
		t.Errorf("unexpected acr.loa.map, got %v", got)
	}
}

func TestIntegrationRealmOrganizationsEnabled(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "org-realm"
    enabled: true
    organizationsEnabled: true
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	realm, err := kc.GetRealm(ctx, "org-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm["organizationsEnabled"] != true {
		t.Errorf("expected organizationsEnabled=true, got %v", realm["organizationsEnabled"])
	}
}

func TestIntegrationClientAttributesMerge(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "client-attr-realm"
    enabled: true
    clients:
      - clientId: "attr-app"
        enabled: true
        attributes:
          "post.logout.redirect.uris": "+"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	clients, err := kc.GetClients(ctx, "client-attr-realm", "attr-app")
	if err != nil {
		t.Fatalf("getting client: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client attr-app not found")
	}
	uuid, ok := clients[0]["id"].(string)
	if !ok || uuid == "" {
		t.Fatalf("client attr-app has no usable id: %v", clients[0]["id"])
	}

	// Simulate an external actor writing an attribute the config does not know.
	attrs, ok := clients[0]["attributes"].(map[string]any)
	if !ok {
		attrs = map[string]any{}
	}
	attrs["setOutOfBand"] = "yes"
	if err := kc.UpdateClient(ctx, "client-attr-realm", uuid, map[string]any{
		"id":         uuid,
		"clientId":   "attr-app",
		"attributes": attrs,
	}); err != nil {
		t.Fatalf("setting out-of-band attribute: %v", err)
	}

	// Re-running must not drop it.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	clients, err = kc.GetClients(ctx, "client-attr-realm", "attr-app")
	if err != nil {
		t.Fatalf("getting client after second run: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("client attr-app disappeared after the second run")
	}
	attrs, ok = clients[0]["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("expected attributes map, got %T", clients[0]["attributes"])
	}

	if got := attrs["setOutOfBand"]; got != "yes" {
		t.Errorf("out-of-band client attribute was clobbered, got %v", got)
	}
	if got := attrs["post.logout.redirect.uris"]; got != "+" {
		t.Errorf("configured attribute missing, got %v", got)
	}
}

func TestIntegrationClientScopes(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "scope-realm"
    enabled: true
    clientScopes:
      - name: "orders:read"
        description: "Read orders"
        type: "optional"
        attributes:
          "include.in.token.scope": "true"
          "display.on.consent.screen": "false"
        protocolMappers:
          - name: "orders-audience"
            protocol: "openid-connect"
            protocolMapper: "oidc-audience-mapper"
            config:
              "included.client.audience": "orders-api"
              "access.token.claim": "true"
    clients:
      - clientId: "orders-app"
        enabled: true
        optionalClientScopes:
          - "orders:read"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	scopes, err := kc.GetClientScopes(ctx, "scope-realm")
	if err != nil {
		t.Fatalf("getting client scopes: %v", err)
	}

	var scopeID string
	for _, s := range scopes {
		if s["name"] == "orders:read" {
			scopeID, _ = s["id"].(string)
		}
	}
	if scopeID == "" {
		t.Fatal("client scope orders:read was not created")
	}

	mappers, err := kc.GetProtocolMappers(ctx, "scope-realm", client.MapperContainerClientScopes, scopeID)
	if err != nil {
		t.Fatalf("getting scope protocol mappers: %v", err)
	}
	if len(mappers) != 1 || mappers[0]["name"] != "orders-audience" {
		t.Errorf("unexpected scope protocol mappers: %v", mappers)
	}

	realmOptional, err := kc.GetRealmClientScopes(ctx, "scope-realm", client.ClientScopeOptional)
	if err != nil {
		t.Fatalf("getting realm optional scopes: %v", err)
	}
	if !containsScopeNamed(realmOptional, "orders:read") {
		t.Errorf("scope was not assigned to realm optionals: %v", realmOptional)
	}

	clients, err := kc.GetClients(ctx, "scope-realm", "orders-app")
	if err != nil || len(clients) == 0 {
		t.Fatalf("getting client: %v", err)
	}
	uuid, _ := clients[0]["id"].(string)

	clientOptional, err := kc.GetClientScopeAssignments(ctx, "scope-realm", uuid, client.ClientScopeOptional)
	if err != nil {
		t.Fatalf("getting client optional scopes: %v", err)
	}
	if !containsScopeNamed(clientOptional, "orders:read") {
		t.Errorf("scope was not assigned to the client: %v", clientOptional)
	}
}

// TestIntegrationClientScopeAssignmentOnUpdate pins the behaviour that motivated
// explicit scope assignment: Keycloak honours the inline defaultClientScopes
// field of the client representation only when the client is created, so adding
// a scope to an existing client's config must go through the dedicated
// assignment endpoint to take effect.
func TestIntegrationClientScopeAssignmentOnUpdate(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	before := `
realms:
  - realm: "scope-update-realm"
    enabled: true
    clientScopes:
      - name: "late:scope"
    clients:
      - clientId: "late-app"
        enabled: true
`
	after := `
realms:
  - realm: "scope-update-realm"
    enabled: true
    clientScopes:
      - name: "late:scope"
    clients:
      - clientId: "late-app"
        enabled: true
        defaultClientScopes:
          - "late:scope"
`
	ctx := context.Background()

	cfg, err := config.Load(writeTestConfig(t, before))
	if err != nil {
		t.Fatal(err)
	}
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	cfg, err = config.Load(writeTestConfig(t, after))
	if err != nil {
		t.Fatal(err)
	}
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	clients, err := kc.GetClients(ctx, "scope-update-realm", "late-app")
	if err != nil || len(clients) == 0 {
		t.Fatalf("getting client: %v", err)
	}
	uuid, _ := clients[0]["id"].(string)

	assigned, err := kc.GetClientScopeAssignments(ctx, "scope-update-realm", uuid, client.ClientScopeDefault)
	if err != nil {
		t.Fatalf("getting client default scopes: %v", err)
	}
	if !containsScopeNamed(assigned, "late:scope") {
		t.Errorf("scope added to an existing client was not assigned: %v", assigned)
	}
}

// TestIntegrationClientScopeTypeChange pins the fix for silent optional/default
// drift on a client. Keycloak answers an assignment that conflicts with the
// existing one with 204 and keeps the old type, so moving a scope from
// optionalClientScopes to defaultClientScopes used to produce a green run and
// an unchanged client — the dangerous direction, since a default scope rides in
// every token whether the client asked for it or not.
//
// The scope carries no realm-level type here, to isolate the client-level
// behaviour from the realm-level one, which fails loudly instead — see
// TestIntegrationRealmClientScopeTypeChange.
func TestIntegrationClientScopeTypeChange(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const realm = "scope-type-realm"

	optional := `
realms:
  - realm: "scope-type-realm"
    enabled: true
    clientScopes:
      - name: "clearing"
    clients:
      - clientId: "bff"
        enabled: true
        optionalClientScopes:
          - "clearing"
`
	asDefault := `
realms:
  - realm: "scope-type-realm"
    enabled: true
    clientScopes:
      - name: "clearing"
    clients:
      - clientId: "bff"
        enabled: true
        defaultClientScopes:
          - "clearing"
`
	ctx := context.Background()

	for _, yaml := range []string{optional, asDefault} {
		cfg, err := config.Load(writeTestConfig(t, yaml))
		if err != nil {
			t.Fatal(err)
		}
		if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	}

	uuid := clientUUID(t, kc, realm, "bff")

	assigned, err := kc.GetClientScopeAssignments(ctx, realm, uuid, client.ClientScopeDefault)
	if err != nil {
		t.Fatalf("getting client default scopes: %v", err)
	}
	if !containsScopeNamed(assigned, "clearing") {
		t.Errorf("scope moved to defaultClientScopes is not a default scope of the client: %v", assigned)
	}

	assigned, err = kc.GetClientScopeAssignments(ctx, realm, uuid, client.ClientScopeOptional)
	if err != nil {
		t.Fatalf("getting client optional scopes: %v", err)
	}
	if containsScopeNamed(assigned, "clearing") {
		t.Errorf("scope moved to defaultClientScopes is still optional on the client: %v", assigned)
	}
}

// TestIntegrationRealmClientScopeTypeChange covers the realm-level half of the
// same change. Keycloak is not silent here: it answers the conflicting
// assignment with 409 Duplicate resource error, so changing a scope's type used
// to abort the run outright. Detaching first makes the change converge.
func TestIntegrationRealmClientScopeTypeChange(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const realm = "realm-scope-type-realm"

	optional := `
realms:
  - realm: "realm-scope-type-realm"
    enabled: true
    clientScopes:
      - name: "clearing"
        type: "optional"
`
	asDefault := `
realms:
  - realm: "realm-scope-type-realm"
    enabled: true
    clientScopes:
      - name: "clearing"
        type: "default"
`
	ctx := context.Background()

	for _, yaml := range []string{optional, asDefault} {
		cfg, err := config.Load(writeTestConfig(t, yaml))
		if err != nil {
			t.Fatal(err)
		}
		if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	}

	assigned, err := kc.GetRealmClientScopes(ctx, realm, client.ClientScopeDefault)
	if err != nil {
		t.Fatalf("getting realm default scopes: %v", err)
	}
	if !containsScopeNamed(assigned, "clearing") {
		t.Errorf("scope with type default is not a realm default scope: %v", assigned)
	}

	assigned, err = kc.GetRealmClientScopes(ctx, realm, client.ClientScopeOptional)
	if err != nil {
		t.Fatalf("getting realm optional scopes: %v", err)
	}
	if containsScopeNamed(assigned, "clearing") {
		t.Errorf("scope with type default is still a realm optional scope: %v", assigned)
	}
}

func containsScopeNamed(scopes []map[string]any, name string) bool {
	for _, s := range scopes {
		if s["name"] == name {
			return true
		}
	}
	return false
}

func TestIntegrationOrganizations(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "orgs-realm"
    enabled: true
    organizationsEnabled: true
    users:
      - username: "alice"
        password: "alice-pw"
        enabled: true
        email: "alice@acme.com"
    organizations:
      - name: "acme"
        alias: "acme"
        enabled: true
        description: "ACME Corp"
        redirectUrl: "https://acme.example.com"
        domains:
          - name: "acme.com"
            verified: true
        attributes:
          tier:
            - "gold"
        members:
          - "alice"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	orgs, err := kc.GetOrganizations(ctx, "orgs-realm", "acme")
	if err != nil {
		t.Fatalf("getting organizations: %v", err)
	}
	if len(orgs) != 1 {
		t.Fatalf("expected 1 organization, got %d: %v", len(orgs), orgs)
	}

	org := orgs[0]
	orgID, _ := org["id"].(string)
	if org["name"] != "acme" {
		t.Errorf("unexpected organization name: %v", org["name"])
	}
	if org["description"] != "ACME Corp" {
		t.Errorf("unexpected description: %v", org["description"])
	}

	domains, ok := org["domains"].([]any)
	if !ok || len(domains) != 1 {
		t.Fatalf("unexpected domains: %v", org["domains"])
	}
	domain, _ := domains[0].(map[string]any)
	if domain["name"] != "acme.com" {
		t.Errorf("unexpected domain: %v", domain)
	}

	// The member endpoint takes the user ID as a bare JSON string rather than
	// an object, which is unique among the endpoints this client calls.
	members, err := kc.GetOrganizationMembers(ctx, "orgs-realm", orgID)
	if err != nil {
		t.Fatalf("getting organization members: %v", err)
	}
	found := false
	for _, m := range members {
		if m["username"] == "alice" {
			found = true
		}
	}
	if !found {
		t.Errorf("alice was not added as an organization member: %v", members)
	}

	// Re-running must not duplicate the membership or fail.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	members, err = kc.GetOrganizationMembers(ctx, "orgs-realm", orgID)
	if err != nil {
		t.Fatalf("getting organization members after second run: %v", err)
	}
	count := 0
	for _, m := range members {
		if m["username"] == "alice" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 membership for alice, got %d", count)
	}
}

func TestIntegrationOrganizationGroups(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "orggroups-realm"
    enabled: true
    organizationsEnabled: true
    users:
      - username: "alice"
        password: "alice-pw"
        enabled: true
        email: "alice@acme.com"
      - username: "mallory"
        password: "mallory-pw"
        enabled: true
        email: "mallory@example.com"
    organizations:
      - name: "acme"
        alias: "acme"
        enabled: true
        domains:
          - name: "acme.com"
        members:
          - "alice"
        groups:
          - name: "engineering"
            attributes:
              tier:
                - "gold"
            members:
              - "alice"
              # mallory is not an organization member, so this is warned about
              # and skipped rather than failing the run.
              - "mallory"
            subGroups:
              - name: "backend"
                members:
                  - "alice"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	orgs, err := kc.GetOrganizations(ctx, "orggroups-realm", "acme")
	if err != nil || len(orgs) == 0 {
		t.Fatalf("getting organization: %v", err)
	}
	orgID, _ := orgs[0]["id"].(string)

	groups, err := kc.GetOrganizationGroups(ctx, "orggroups-realm", orgID, "")
	if err != nil {
		t.Fatalf("getting organization groups: %v", err)
	}
	var engID string
	for _, g := range groups {
		if g["name"] == "engineering" {
			engID, _ = g["id"].(string)
		}
	}
	if engID == "" {
		t.Fatalf("group engineering not created: %v", groups)
	}

	// Organization groups must not leak into the realm's own groups.
	realmGroups, err := kc.GetGroups(ctx, "orggroups-realm", "", "engineering")
	if err != nil {
		t.Fatalf("getting realm groups: %v", err)
	}
	if len(realmGroups) != 0 {
		t.Errorf("organization group leaked into realm groups: %v", realmGroups)
	}

	children, err := kc.GetOrganizationGroups(ctx, "orggroups-realm", orgID, engID)
	if err != nil {
		t.Fatalf("getting subgroups: %v", err)
	}
	if len(children) != 1 || children[0]["name"] != "backend" {
		t.Errorf("unexpected subgroups: %v", children)
	}

	members, err := kc.GetOrganizationGroupMembers(ctx, "orggroups-realm", orgID, engID)
	if err != nil {
		t.Fatalf("getting group members: %v", err)
	}
	names := map[string]bool{}
	for _, m := range members {
		if u, ok := m["username"].(string); ok {
			names[u] = true
		}
	}
	if !names["alice"] {
		t.Errorf("alice was not added to the group: %v", members)
	}
	if names["mallory"] {
		t.Error("mallory is not an organization member and must not have been added")
	}

	// Second run must be a clean no-op.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	groups, err = kc.GetOrganizationGroups(ctx, "orggroups-realm", orgID, "")
	if err != nil {
		t.Fatalf("getting groups after second run: %v", err)
	}
	count := 0
	for _, g := range groups {
		if g["name"] == "engineering" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 engineering group after two runs, got %d", count)
	}

	children, err = kc.GetOrganizationGroups(ctx, "orggroups-realm", orgID, engID)
	if err != nil {
		t.Fatalf("getting subgroups after second run: %v", err)
	}
	if len(children) != 1 {
		t.Errorf("expected exactly 1 subgroup after two runs, got %d: %v", len(children), children)
	}
}

func TestIntegrationAuthenticationFlowStepUp(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "stepup-realm"
    enabled: true
    acrLoaMap:
      silver: 1
      gold: 2
    authenticationFlows:
      # Built from scratch: steps added to a copyFrom flow land beside its
      # ALTERNATIVE steps, and Keycloak then ignores those, login form included.
      - alias: "browser-step-up"
        description: "Browser flow with LoA step-up"
        executions:
          - provider: "auth-cookie"
            requirement: "ALTERNATIVE"
          - subflow: "stepup-levels"
            requirement: "ALTERNATIVE"
            executions:
              - subflow: "stepup-silver"
                requirement: "CONDITIONAL"
                executions:
                  - provider: "conditional-level-of-authentication"
                    requirement: "REQUIRED"
                    config:
                      alias: "silver-condition"
                      loa-condition-level: "1"
                  - provider: "auth-username-password-form"
                    requirement: "REQUIRED"
              - subflow: "stepup-gold"
                requirement: "CONDITIONAL"
                executions:
                  - provider: "conditional-level-of-authentication"
                    requirement: "REQUIRED"
                    config:
                      alias: "gold-condition"
                      loa-condition-level: "2"
                  - provider: "auth-otp-form"
                    requirement: "REQUIRED"
    authenticationBindings:
      browserFlow: "browser-step-up"
    clients:
      - clientId: "stepup-app"
        enabled: true
        redirectUris: ["http://localhost/*"]
        acrLoaMap:
          gold: 2
        authenticationFlowBindingOverrides:
          browser: "browser-step-up"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	flows, err := kc.GetAuthenticationFlows(ctx, "stepup-realm")
	if err != nil {
		t.Fatalf("getting flows: %v", err)
	}
	var flowID string
	for _, f := range flows {
		if f["alias"] == "browser-step-up" {
			flowID, _ = f["id"].(string)
		}
	}
	if flowID == "" {
		t.Fatal("flow browser-step-up was not created")
	}

	executions, err := kc.GetAuthenticationFlowExecutions(ctx, "stepup-realm", "browser-step-up")
	if err != nil {
		t.Fatalf("getting flow executions: %v", err)
	}

	// Executions are listed depth-first in the order declared; the gold
	// subflow's condition and OTP form follow it.
	subflowIdx, conditionIdx, otpIdx := -1, -1, -1
	for i, e := range executions {
		if e["displayName"] == "stepup-gold" {
			subflowIdx = i
		}
		switch e["providerId"] {
		case "conditional-level-of-authentication":
			if e["requirement"] != "REQUIRED" {
				t.Errorf("condition requirement: expected REQUIRED, got %v", e["requirement"])
			}
			if e["authenticationConfig"] == nil {
				t.Error("conditional-level-of-authentication has no config attached")
			}
			if subflowIdx >= 0 && conditionIdx < 0 {
				conditionIdx = i
			}
		case "auth-otp-form":
			otpIdx = i
		}
	}

	if subflowIdx < 0 {
		t.Fatalf("subflow stepup-gold not found: %v", executions)
	}
	if conditionIdx < 0 || otpIdx < 0 {
		t.Fatalf("nested executions not found: %v", executions)
	}
	if !(subflowIdx < conditionIdx && conditionIdx < otpIdx) {
		t.Errorf("executions are out of declared order: subflow=%d condition=%d otp=%d", subflowIdx, conditionIdx, otpIdx)
	}
	if executions[subflowIdx]["requirement"] != "CONDITIONAL" {
		t.Errorf("subflow requirement: expected CONDITIONAL, got %v", executions[subflowIdx]["requirement"])
	}

	realm, err := kc.GetRealm(ctx, "stepup-realm")
	if err != nil {
		t.Fatalf("getting realm: %v", err)
	}
	if realm["browserFlow"] != "browser-step-up" {
		t.Errorf("browserFlow binding: expected browser-step-up, got %v", realm["browserFlow"])
	}
	attrs, _ := realm["attributes"].(map[string]any)
	if got := attrs["acr.loa.map"]; got != `{"gold":2,"silver":1}` {
		t.Errorf("unexpected realm acr.loa.map: %v", got)
	}

	clients, err := kc.GetClients(ctx, "stepup-realm", "stepup-app")
	if err != nil || len(clients) == 0 {
		t.Fatalf("getting client: %v", err)
	}
	overrides, ok := clients[0]["authenticationFlowBindingOverrides"].(map[string]any)
	if !ok {
		t.Fatalf("expected flow binding overrides, got %T", clients[0]["authenticationFlowBindingOverrides"])
	}
	// The client representation stores flow IDs here, not aliases.
	if overrides["browser"] != flowID {
		t.Errorf("expected browser override to be flow id %q, got %v", flowID, overrides["browser"])
	}

	// A flow can have the right structure and still lock everyone out, so the
	// bound client must actually offer a username and password form.
	page := loginPage(t, sharedBaseURL, "stepup-realm", "stepup-app", "http://localhost/cb")
	if !strings.Contains(page, `id="kc-form-login"`) || strings.Contains(page, "Invalid username or password") {
		t.Errorf("the step-up flow does not offer a login form")
	}
}

// loginPage fetches the first page of a browser login for a client, as a
// browser following the authorization endpoint would see it.
func loginPage(t *testing.T, baseURL, realm, clientID, redirectURI string) string {
	t.Helper()

	q := url.Values{
		"client_id":     {clientID},
		"response_type": {"code"},
		"scope":         {"openid"},
		"redirect_uri":  {redirectURI},
	}

	resp, err := http.Get(baseURL + "/realms/" + realm + "/protocol/openid-connect/auth?" + q.Encode())
	if err != nil {
		t.Fatalf("requesting the login page: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the login page: %v", err)
	}

	return string(body)
}

// TestIntegrationAuthenticationFlowNotReconciled pins the create-only contract:
// an existing flow is left exactly as it is, so a change made outside the config
// survives a re-run. If flow reconciliation is ever added, this test is the one
// that should be rewritten deliberately rather than quietly deleted.
func TestIntegrationAuthenticationFlowNotReconciled(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "flow-stable-realm"
    enabled: true
    authenticationFlows:
      - alias: "custom-flow"
        executions:
          - provider: "auth-cookie"
            requirement: "ALTERNATIVE"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Change the requirement out-of-band.
	executions, err := kc.GetAuthenticationFlowExecutions(ctx, "flow-stable-realm", "custom-flow")
	if err != nil || len(executions) == 0 {
		t.Fatalf("getting executions: %v", err)
	}
	execution := executions[0]
	execution["requirement"] = "DISABLED"
	if err := kc.UpdateAuthenticationFlowExecution(ctx, "flow-stable-realm", "custom-flow", execution); err != nil {
		t.Fatalf("changing requirement out-of-band: %v", err)
	}

	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	executions, err = kc.GetAuthenticationFlowExecutions(ctx, "flow-stable-realm", "custom-flow")
	if err != nil {
		t.Fatalf("getting executions after second run: %v", err)
	}
	if len(executions) != 1 {
		t.Fatalf("expected the flow to still have exactly 1 execution, got %d: %v", len(executions), executions)
	}
	if executions[0]["requirement"] != "DISABLED" {
		t.Errorf("flows are create-only: the out-of-band requirement should survive, got %v", executions[0]["requirement"])
	}
}

func TestIntegrationAuthenticationFlowRejectsBuiltIn(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "builtin-realm"
    enabled: true
    authenticationFlows:
      - alias: "browser"
        executions:
          - provider: "auth-cookie"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	err = provisioner.New(kc, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("expected provisioning to fail for a built-in flow")
	}
	// copyFrom alone is not safe advice: steps added to a copy disable its
	// login steps, so the message has to say so.
	if !strings.Contains(err.Error(), "under a new alias") ||
		!strings.Contains(err.Error(), "don't add REQUIRED or CONDITIONAL steps to a copy") {
		t.Errorf("error should point at a new alias and warn about copies, got: %v", err)
	}
}

// TestIntegrationCompatibilityCheckPasses confirms the gate does not stand in
// the way of a config the server genuinely supports.
func TestIntegrationCompatibilityCheckPasses(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "compat-ok-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "acme"
        domains:
          - name: "acme.com"
        groups:
          - name: "engineering"
    clients:
      - clientId: "exchange-app"
        standardTokenExchangeEnabled: true
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := compat.Verify(ctx, kc, cfg); err != nil {
		t.Fatalf("config should be supported by %s: %v", keycloakImage, err)
	}

	info, err := compat.ReadServerInfo(ctx, kc)
	if err != nil {
		t.Fatalf("ReadServerInfo: %v", err)
	}
	if !info.Parsed {
		t.Errorf("the server version should be parseable, got %q", info.RawVersion)
	}
	if !info.Features["ORGANIZATION"] {
		t.Errorf("ORGANIZATION should be enabled by default, features: %v", info.Features)
	}
}

// TestIntegrationCompatibilityCheckRejectsOldServer runs against a release that
// predates organization groups and asserts the gate refuses the config —
// against a real server rather than a fabricated version string.
func TestIntegrationCompatibilityCheckRejectsOldServer(t *testing.T) {
	// 26.2 has organizations but not organization groups, which arrived in 26.6.
	kc, cleanup := setupKeycloakVersion(t, "keycloak/keycloak:26.2")
	defer cleanup()

	configYAML := `
realms:
  - realm: "compat-old-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "acme"
        domains:
          - name: "acme.com"
        groups:
          - name: "engineering"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	err = compat.Verify(ctx, kc, cfg)
	if err == nil {
		t.Fatal("expected organization groups to be refused on 26.2")
	}
	for _, want := range []string{"organization groups", "26.6", "organizations[0].groups"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}

	// Organizations themselves are supported on 26.2, so a config without
	// groups must still pass — the gate has to be precise, not blanket.
	withoutGroups := `
realms:
  - realm: "compat-old-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "acme"
        domains:
          - name: "acme.com"
`
	cfg, err = config.Load(writeTestConfig(t, withoutGroups))
	if err != nil {
		t.Fatal(err)
	}
	if err := compat.Verify(ctx, kc, cfg); err != nil {
		t.Errorf("organizations without groups should be supported on 26.2: %v", err)
	}
}

// TestIntegrationCapabilityCheckRejectsUnknownProvider asks the real server
// what it offers and confirms a config naming something it does not have is
// refused, with the config path and a suggestion.
func TestIntegrationCapabilityCheckRejectsUnknownProvider(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "capability-realm"
    enabled: true
    authenticationFlows:
      - alias: "typo-flow"
        executions:
          - provider: "auth-cookei"
    clients:
      - clientId: "web"
        protocolMappers:
          - name: "aud"
            protocol: "openid-connect"
            protocolMapper: "oidc-audiance-mapper"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	err = compat.Verify(context.Background(), kc, cfg)
	if err == nil {
		t.Fatal("expected the unknown authenticator and mapper to be refused")
	}

	for _, want := range []string{
		"auth-cookei",
		`did you mean "auth-cookie"`,
		"authenticationFlows[0].executions[0].provider",
		"oidc-audiance-mapper",
		`did you mean "oidc-audience-mapper"`,
		"clients[0].protocolMappers[0].protocolMapper",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}
}

// TestIntegrationCapabilitiesMatchServer confirms the capability lists are read
// correctly from a real server, so the check is not silently comparing against
// nothing.
func TestIntegrationCapabilitiesMatchServer(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()

	info, err := compat.ReadServerInfo(ctx, kc)
	if err != nil {
		t.Fatalf("ReadServerInfo: %v", err)
	}

	caps, err := compat.ReadCapabilities(ctx, kc, info)
	if err != nil {
		t.Fatalf("ReadCapabilities: %v", err)
	}

	// Providers from several of the four lists, to prove they are unioned.
	for _, want := range []string{
		"auth-cookie",                         // authenticator-providers
		"conditional-level-of-authentication", // present while step-up is enabled
		"registration-page-form",              // form-providers
		"client-secret",                       // client-authenticator-providers
	} {
		if !caps.Authenticators[want] {
			t.Errorf("expected provider %q to be reported by the server", want)
		}
	}

	if !caps.ProtocolMappers["openid-connect"]["oidc-audience-mapper"] {
		t.Errorf("expected the OIDC audience mapper, got %d protocols", len(caps.ProtocolMappers))
	}
	if !caps.ProtocolMappers["saml"]["saml-audience-mapper"] {
		t.Error("expected SAML mapper types to be reported too")
	}
}

// TestIntegrationPredictableUserID proves against a real server that a
// configured id is the id the user ends up with.
//
// This matters because Keycloak's create-user endpoint accepts an id in the
// representation and silently discards it — the reason the provisioner creates
// such a user through partial import instead.
func TestIntegrationPredictableUserID(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const wantID = "11111111-2222-3333-4444-555555555555"

	configYAML := `
realms:
  - realm: "uid-realm"
    enabled: true
    roles:
      - name: "app-admin"
    users:
      - username: "alice"
        id: "` + wantID + `"
        password: "alice-pw"
        enabled: true
        email: "alice@example.com"
        roles:
          realm:
            - "app-admin"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	users, err := kc.GetUsers(ctx, "uid-realm", "alice")
	if err != nil || len(users) == 0 {
		t.Fatalf("getting user: %v", err)
	}

	gotID, _ := users[0]["id"].(string)
	if gotID != wantID {
		t.Fatalf("expected the configured id %s, got %s", wantID, gotID)
	}

	// The rest of the reconcile must still have happened: import creates the
	// user, everything after it goes down the normal path.
	if users[0]["email"] != "alice@example.com" {
		t.Errorf("email not applied: %v", users[0]["email"])
	}

	roles, err := kc.GetRealmRoleMappings(ctx, "uid-realm", client.RoleSubjectUsers, gotID)
	if err != nil {
		t.Fatalf("getting role mappings: %v", err)
	}
	if !containsRoleNamed(roles, "app-admin") {
		t.Errorf("realm role not assigned: %v", roles)
	}

	// Re-running must neither fail nor change the id.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	users, err = kc.GetUsers(ctx, "uid-realm", "alice")
	if err != nil || len(users) == 0 {
		t.Fatalf("getting user after second run: %v", err)
	}
	if users[0]["id"] != wantID {
		t.Errorf("id changed on re-run: %v", users[0]["id"])
	}
}

// TestIntegrationPredictableUserIDGetsDefaultRoles: a user created through
// partial import must end up like one created through the users endpoint,
// which grants the realm's default role.
func TestIntegrationPredictableUserIDGetsDefaultRoles(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const wantID = "21111111-2222-3333-4444-555555555555"

	configYAML := `
realms:
  - realm: "uid-default-roles"
    enabled: true
    users:
      - username: "alice"
        id: "` + wantID + `"
        enabled: true
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}

	roles, err := kc.GetRealmRoleMappings(ctx, "uid-default-roles", client.RoleSubjectUsers, wantID)
	if err != nil {
		t.Fatalf("getting role mappings: %v", err)
	}
	if !containsRoleNamed(roles, "default-roles-uid-default-roles") {
		t.Errorf("default role not granted to a user created with a fixed id: %v", roles)
	}
}

// TestIntegrationPredictableUserIDHeldByAnotherUserFails: when the configured
// id already belongs to a different user, the import creates nothing, and the
// run must stop rather than apply alice's password and roles to that user.
func TestIntegrationPredictableUserIDHeldByAnotherUserFails(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const sharedID = "31111111-2222-3333-4444-555555555555"

	first := `
realms:
  - realm: "uid-collision"
    enabled: true
    roles:
      - name: "app-admin"
    users:
      - username: "bob"
        id: "` + sharedID + `"
        enabled: true
`
	cfg, err := config.Load(writeTestConfig(t, first))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	second := `
realms:
  - realm: "uid-collision"
    enabled: true
    roles:
      - name: "app-admin"
    users:
      - username: "alice"
        id: "` + sharedID + `"
        enabled: true
        roles:
          realm:
            - "app-admin"
`
	cfg, err = config.Load(writeTestConfig(t, second))
	if err != nil {
		t.Fatal(err)
	}

	err = provisioner.New(kc, cfg).Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "already belongs to") {
		t.Fatalf("expected the run to fail because the id belongs to bob, got %v", err)
	}

	roles, err := kc.GetRealmRoleMappings(ctx, "uid-collision", client.RoleSubjectUsers, sharedID)
	if err != nil {
		t.Fatalf("getting bob's role mappings: %v", err)
	}
	if containsRoleNamed(roles, "app-admin") {
		t.Errorf("alice's role was granted to bob: %v", roles)
	}
}

// TestIntegrationDryRunPredictableUserIDInExistingRealm: in an existing realm,
// a dry run of a new user with a fixed id must not query the server about a
// user that the run never created.
func TestIntegrationDryRunPredictableUserIDInExistingRealm(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	base := `
realms:
  - realm: "uid-dryrun"
    enabled: true
    roles:
      - name: "app-admin"
`
	cfg, err := config.Load(writeTestConfig(t, base))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("creating the realm: %v", err)
	}

	withUser := base + `    users:
      - username: "alice"
        id: "41111111-2222-3333-4444-555555555555"
        enabled: true
        roles:
          realm:
            - "app-admin"
`
	cfg, err = config.Load(writeTestConfig(t, withUser))
	if err != nil {
		t.Fatal(err)
	}

	if err := provisioner.New(provisioner.NewDryRunAdapter(kc), cfg).Run(ctx); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
}

func containsRoleNamed(roles []map[string]any, name string) bool {
	for _, r := range roles {
		if r["name"] == name {
			return true
		}
	}
	return false
}

// TestIntegrationEnvVarClientIdInRoleKeys covers the whole path for a ${VAR}
// used as the clientId key of a role map, for both a user and a service
// account. Expansion of those keys was previously missing, so the literal
// "${VAR}" reached Keycloak and provisioning failed with "client not found".
func TestIntegrationEnvVarClientIdInRoleKeys(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	t.Setenv("IT_LEDGER_CLIENT_ID", "ledger-api")

	configYAML := `
realms:
  - realm: "envkey-realm"
    enabled: true
    clients:
      - clientId: "${IT_LEDGER_CLIENT_ID}"
        enabled: true
        clientRoles:
          - name: "ledger.read"
      - clientId: "worker"
        enabled: true
        serviceAccountsEnabled: true
        publicClient: false
        serviceAccountRoles:
          clients:
            "${IT_LEDGER_CLIENT_ID}": ["ledger.read"]
    users:
      - username: "alice"
        enabled: true
        roles:
          clients:
            "${IT_LEDGER_CLIENT_ID}": ["ledger.read"]
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	clients, err := kc.GetClients(ctx, "envkey-realm", "ledger-api")
	if err != nil || len(clients) == 0 {
		t.Fatalf("ledger-api client not found: %v", err)
	}
	ledgerUUID := clients[0]["id"].(string)

	users, err := kc.GetUsers(ctx, "envkey-realm", "alice")
	if err != nil || len(users) == 0 {
		t.Fatalf("alice not found: %v", err)
	}

	mappings, err := kc.GetClientRoleMappings(ctx, "envkey-realm", client.RoleSubjectUsers, users[0]["id"].(string), ledgerUUID)
	if err != nil {
		t.Fatal(err)
	}
	if !containsRoleNamed(mappings, "ledger.read") {
		t.Errorf("expected alice to hold ledger.read on ledger-api, got %v", mappings)
	}

	saUsers, err := kc.GetUsers(ctx, "envkey-realm", "service-account-worker")
	if err != nil || len(saUsers) == 0 {
		t.Fatalf("worker service account not found: %v", err)
	}

	saMappings, err := kc.GetClientRoleMappings(ctx, "envkey-realm", client.RoleSubjectUsers, saUsers[0]["id"].(string), ledgerUUID)
	if err != nil {
		t.Fatal(err)
	}
	if !containsRoleNamed(saMappings, "ledger.read") {
		t.Errorf("expected worker service account to hold ledger.read, got %v", saMappings)
	}
}

// TestIntegrationClientFullScopeAllowed proves the flag reaches Keycloak and,
// more importantly, that a second run which still declares it does not widen
// the client back to Keycloak's permissive default. It also pins the default
// itself: a client that never declares the flag comes out true.
func TestIntegrationClientFullScopeAllowed(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "fullscope-realm"
    enabled: true
    clients:
      - clientId: "scoped-app"
        enabled: true
        publicClient: false
        fullScopeAllowed: false
      - clientId: "default-app"
        enabled: true
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	fullScopeOf := func(clientID string) bool {
		t.Helper()
		clients, err := kc.GetClients(ctx, "fullscope-realm", clientID)
		if err != nil || len(clients) == 0 {
			t.Fatalf("client %q not found: %v", clientID, err)
		}
		v, ok := clients[0]["fullScopeAllowed"].(bool)
		if !ok {
			t.Fatalf("client %q: fullScopeAllowed missing or not a bool: %v", clientID, clients[0]["fullScopeAllowed"])
		}
		return v
	}

	if fullScopeOf("scoped-app") {
		t.Error("expected scoped-app to have fullScopeAllowed=false")
	}
	if !fullScopeOf("default-app") {
		t.Error("expected default-app to keep Keycloak's default fullScopeAllowed=true")
	}

	// Re-run: the update path must not widen the scoped client back.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if fullScopeOf("scoped-app") {
		t.Error("expected scoped-app to still have fullScopeAllowed=false after a second run")
	}
}

// TestIntegrationIdentityProviders covers the whole identity provider path
// against a live server, and in particular the one thing unit tests cannot
// prove: that a second run does not destroy state it never declared.
//
// Keycloak's identity provider update is a full replace, so the reconciler
// merges over the server's representation. This sets a config key out of band
// between two runs and asserts it survives, along with the stored client
// secret, which reads back masked and would be deleted if the key were omitted.
func TestIntegrationIdentityProviders(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "idp-realm"
    enabled: true
    organizationsEnabled: true
    identityProviders:
      - alias: "corp"
        displayName: "Corporate SSO"
        providerId: "oidc"
        enabled: true
        trustEmail: true
        config:
          clientId: "kc-broker"
          clientSecret: "broker-secret"
          authorizationUrl: "https://idp.example.com/authorize"
          tokenUrl: "https://idp.example.com/token"
        mappers:
          - name: "email-mapper"
            identityProviderMapper: "oidc-user-attribute-idp-mapper"
            config:
              claim: "email"
              user.attribute: "email"
      # This one never declares clientSecret. Its secret is set out of band
      # below, and must survive a re-run: Keycloak reads it back masked, so the
      # only way to keep it is to carry the mask forward.
      - alias: "corp-nosecret"
        providerId: "oidc"
        config:
          clientId: "kc-broker-2"
          authorizationUrl: "https://idp2.example.com/authorize"
          tokenUrl: "https://idp2.example.com/token"
    organizations:
      - name: "acme"
        domains:
          - name: "acme.test"
        identityProviders:
          - "corp"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	find := func(alias string) map[string]any {
		t.Helper()

		providers, err := kc.GetIdentityProviders(ctx, "idp-realm")
		if err != nil {
			t.Fatal(err)
		}

		for _, p := range providers {
			if p["alias"] == alias {
				return p
			}
		}

		t.Fatalf("identity provider %q not found", alias)

		return nil
	}

	idp := find("corp")
	if idp["displayName"] != "Corporate SSO" {
		t.Errorf("displayName: got %v", idp["displayName"])
	}
	if idp["trustEmail"] != true {
		t.Errorf("trustEmail: got %v", idp["trustEmail"])
	}

	idpConfig, _ := idp["config"].(map[string]any)
	if idpConfig["clientId"] != "kc-broker" {
		t.Errorf("clientId: got %v", idpConfig["clientId"])
	}

	// Mappers landed.
	mappers, err := kc.GetIdentityProviderMappers(ctx, "idp-realm", "corp")
	if err != nil {
		t.Fatal(err)
	}
	if len(mappers) != 1 || mappers[0]["name"] != "email-mapper" {
		t.Fatalf("unexpected mappers: %v", mappers)
	}

	// The organization link landed.
	orgs, err := kc.GetOrganizations(ctx, "idp-realm", "acme")
	if err != nil || len(orgs) == 0 {
		t.Fatalf("organization acme not found: %v", err)
	}
	orgID := orgs[0]["id"].(string)

	linked, err := kc.GetOrganizationIdentityProviders(ctx, "idp-realm", orgID)
	if err != nil {
		t.Fatal(err)
	}
	if len(linked) != 1 || linked[0]["alias"] != "corp" {
		t.Errorf("expected corp linked to acme, got %v", linked)
	}

	// Set state out of band, the way an operator or another tool would: an
	// extra config key on corp, and a client secret on the provider whose
	// config never mentions one.
	setOutOfBand := func(alias string, extra map[string]string) {
		t.Helper()

		current := find(alias)

		cfg, _ := current["config"].(map[string]any)

		merged := make(map[string]any, len(cfg)+len(extra))
		for k, v := range cfg {
			merged[k] = v
		}

		for k, v := range extra {
			merged[k] = v
		}

		body := make(map[string]any, len(current))
		for k, v := range current {
			body[k] = v
		}

		body["config"] = merged
		delete(body, "internalId")
		delete(body, "organizationId")
		delete(body, "types")

		if err := kc.UpdateIdentityProvider(ctx, "idp-realm", alias, body); err != nil {
			t.Fatalf("out-of-band update of %q: %v", alias, err)
		}
	}

	setOutOfBand("corp", map[string]string{"defaultScope": "openid email profile"})
	setOutOfBand("corp-nosecret", map[string]string{"clientSecret": "set-out-of-band"})

	// Re-run. The config never mentions defaultScope, and mentions
	// clientSecret only as the literal it first set.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run failed: %v", err)
	}

	after, _ := find("corp")["config"].(map[string]any)

	if after["defaultScope"] != "openid email profile" {
		t.Errorf("an unmanaged config key must survive a re-run, got %v", after["defaultScope"])
	}
	if after["clientId"] != "kc-broker" {
		t.Errorf("clientId after re-run: got %v", after["clientId"])
	}

	// The real masked-secret case: this provider's config never declares a
	// secret, so the only thing keeping it alive is the merge carrying the
	// mask forward. Keycloak reads it back masked, so presence is the
	// assertion — omitting the key deletes the stored secret outright.
	noSecret, _ := find("corp-nosecret")["config"].(map[string]any)
	if _, present := noSecret["clientSecret"]; !present {
		t.Error("a clientSecret set out of band was deleted by the re-run — the body must carry the mask forward")
	}

	// Re-running must not duplicate the mapper.
	mappers, err = kc.GetIdentityProviderMappers(ctx, "idp-realm", "corp")
	if err != nil {
		t.Fatal(err)
	}
	if len(mappers) != 1 {
		t.Errorf("expected the mapper to be updated, not duplicated, got %d", len(mappers))
	}
}

// TestIntegrationIdentityProviderUnknownOrganizationAliasFails pins the
// deliberate difference from a missing member, which is warned about and
// skipped: an alias naming no provider is a config error and fails the run.
func TestIntegrationIdentityProviderUnknownOrganizationAliasFails(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "idp-missing-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "acme"
        domains:
          - name: "acme.test"
        identityProviders:
          - "does-not-exist"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	err = provisioner.New(kc, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("expected an unknown identity provider alias to fail the run")
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("error should name the alias, got: %v", err)
	}
}

// TestIntegrationOrganizationWithManyMembersIsIdempotent covers a listing
// default rather than a code path: Keycloak returns only the first 10 members
// of an organization unless asked otherwise. Without an explicit max the
// provisioner's "already a member" set is truncated, so members 11 and beyond
// are re-added on every run and Keycloak answers 409.
//
// Twelve members is the smallest count that crosses the boundary and leaves the
// failure unambiguous.
func TestIntegrationOrganizationWithManyMembersIsIdempotent(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	var users, members strings.Builder

	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&users, "      - username: \"member%02d\"\n        enabled: true\n        email: \"member%02d@acme.test\"\n        emailVerified: true\n", i, i)
		fmt.Fprintf(&members, "          - \"member%02d\"\n", i)
	}

	configYAML := `
realms:
  - realm: "manymembers-realm"
    enabled: true
    organizationsEnabled: true
    users:
` + users.String() + `    organizations:
      - name: "acme"
        domains:
          - name: "acme.test"
        members:
` + members.String()

	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	orgs, err := kc.GetOrganizations(ctx, "manymembers-realm", "acme")
	if err != nil || len(orgs) == 0 {
		t.Fatalf("organization not found: %v", err)
	}

	all, err := kc.GetOrganizationMembers(ctx, "manymembers-realm", orgs[0]["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 12 {
		t.Errorf("expected the listing to return all 12 members, got %d", len(all))
	}

	// The second run is the assertion: every member already exists, so a
	// truncated listing makes the provisioner re-add the ones it cannot see.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run must be idempotent for an organization above the listing default: %v", err)
	}
}

// TestIntegrationOrganizationGroupWithManySubgroupsIsIdempotent covers the
// children listing default, which is 10. Unlike realm groups — whose lookup
// asks Keycloak for an exact name and so is never truncated — organization
// groups are listed whole and matched by name here, so past the tenth subgroup
// the provisioner stops seeing what already exists.
func TestIntegrationOrganizationGroupWithManySubgroupsIsIdempotent(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	var subs strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&subs, "              - name: \"sub%02d\"\n", i)
	}

	configYAML := `
realms:
  - realm: "manysubs-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "acme"
        domains:
          - name: "acme.test"
        groups:
          - name: "engineering"
            subGroups:
` + subs.String()

	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	orgs, err := kc.GetOrganizations(ctx, "manysubs-realm", "acme")
	if err != nil || len(orgs) == 0 {
		t.Fatalf("organization not found: %v", err)
	}
	orgID := orgs[0]["id"].(string)

	top, err := kc.GetOrganizationGroups(ctx, "manysubs-realm", orgID, "")
	if err != nil || len(top) == 0 {
		t.Fatalf("engineering group not found: %v", err)
	}

	children, err := kc.GetOrganizationGroups(ctx, "manysubs-realm", orgID, top[0]["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 12 {
		t.Errorf("expected the children listing to return all 12 subgroups, got %d", len(children))
	}

	// Second run: every subgroup exists, so a truncated listing makes the
	// provisioner try to create the ones it cannot see.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run must be idempotent above the children listing default: %v", err)
	}
}

// TestIntegrationOrganizationUpdateIsIdempotent covers the whole second-run
// path for an organization, which failed outright before this fix.
//
// Keycloak's organization update is not a sparse patch, and says so
// inconsistently: a missing alias is a 400 whose message claims something tried
// to change it, missing domains and redirectUrl are cleared silently, and
// supplied attributes replace the whole map. Only the first is visible as an
// error, so fixing it alone would have exposed the rest.
func TestIntegrationOrganizationUpdateIsIdempotent(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "orgupdate-realm"
    enabled: true
    organizationsEnabled: true
    organizations:
      - name: "Acme"
        alias: "acme"
        description: "Acme Corporation"
        redirectUrl: "https://acme.test/back"
        domains:
          - name: "acme.test"
          - name: "acme.example"
        attributes:
          tier:
            - "gold"
      # Declares neither domains nor redirectUrl, so only the merge can keep
      # what is set on the server. Keycloak allows an organization with no
      # domains, so this is a config someone would really write.
      - name: "Globex"
        alias: "globex"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	orgs, err := kc.GetOrganizations(ctx, "orgupdate-realm", "Acme")
	if err != nil || len(orgs) == 0 {
		t.Fatalf("organization not found: %v", err)
	}
	orgID := orgs[0]["id"].(string)

	// Assert the create path before touching anything. Checking attributes only
	// at the end would pass even if create dropped them, because the second
	// run's merge puts them back.
	created, err := kc.GetOrganization(ctx, "orgupdate-realm", orgID)
	if err != nil {
		t.Fatal(err)
	}

	createdAttrs, _ := created["attributes"].(map[string]any)
	if _, ok := createdAttrs["tier"]; !ok {
		t.Errorf("create must send configured attributes, got %v", created["attributes"])
	}

	// Set an attribute out of band, the way an operator would. The config never
	// mentions it, so only a merge keeps it.
	current, err := kc.GetOrganization(ctx, "orgupdate-realm", orgID)
	if err != nil {
		t.Fatal(err)
	}

	attrs, _ := current["attributes"].(map[string]any)
	if attrs == nil {
		attrs = map[string]any{}
	}
	attrs["region"] = []any{"eu"}
	current["attributes"] = attrs

	if err := kc.UpdateOrganization(ctx, "orgupdate-realm", orgID, current); err != nil {
		t.Fatalf("out-of-band update: %v", err)
	}

	// Globex declares neither, so set both out of band.
	globexes, err := kc.GetOrganizations(ctx, "orgupdate-realm", "Globex")
	if err != nil || len(globexes) == 0 {
		t.Fatalf("Globex not found: %v", err)
	}
	globexID := globexes[0]["id"].(string)

	globex, err := kc.GetOrganization(ctx, "orgupdate-realm", globexID)
	if err != nil {
		t.Fatal(err)
	}

	globex["redirectUrl"] = "https://globex.test/back"
	globex["domains"] = []any{map[string]any{"name": "globex.test", "verified": false}}

	if err := kc.UpdateOrganization(ctx, "orgupdate-realm", globexID, globex); err != nil {
		t.Fatalf("out-of-band update of Globex: %v", err)
	}

	// The second run is the assertion: it used to fail here with
	// 400 "Cannot change the alias".
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run must succeed against an existing organization: %v", err)
	}

	after, err := kc.GetOrganization(ctx, "orgupdate-realm", orgID)
	if err != nil {
		t.Fatal(err)
	}

	if after["alias"] != "acme" {
		t.Errorf("alias: got %v", after["alias"])
	}
	if after["redirectUrl"] != "https://acme.test/back" {
		t.Errorf("redirectUrl was cleared by the update: got %v", after["redirectUrl"])
	}

	domains, _ := after["domains"].([]any)
	if len(domains) != 2 {
		t.Errorf("expected both domains to survive the update, got %v", after["domains"])
	}

	afterAttrs, _ := after["attributes"].(map[string]any)
	if _, ok := afterAttrs["tier"]; !ok {
		t.Errorf("configured attribute missing: %v", afterAttrs)
	}
	if _, ok := afterAttrs["region"]; !ok {
		t.Errorf("an attribute set out of band must survive a run that does not declare it: %v", afterAttrs)
	}

	// Globex is the honest test of the silent clears: its config declares
	// neither field, so nothing but the merge puts them back.
	afterGlobex, err := kc.GetOrganization(ctx, "orgupdate-realm", globexID)
	if err != nil {
		t.Fatal(err)
	}

	if afterGlobex["redirectUrl"] != "https://globex.test/back" {
		t.Errorf("a redirectUrl the config does not declare was cleared: got %v", afterGlobex["redirectUrl"])
	}

	if domains, _ := afterGlobex["domains"].([]any); len(domains) != 1 {
		t.Errorf("a domain the config does not declare was cleared: got %v", afterGlobex["domains"])
	}
}

// totpCode computes a TOTP code the way Keycloak validates one.
//
// The subtlety worth stating: Keycloak uses the stored secret's characters
// directly as the HMAC key. It does not base32-decode them — base32 is only
// how the secret is presented to an authenticator app. Keying off the decoded
// bytes produces codes Keycloak rejects, which looks like a seeding failure
// rather than a client-side mistake.
func totpCode(secret string) string {
	counter := uint64(time.Now().Unix() / 30)

	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)

	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write(buf[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff

	return fmt.Sprintf("%06d", value%1000000)
}

// TestIntegrationUserTOTPCredential proves a seeded TOTP credential is usable,
// which is the whole point of the feature: without it a realm cannot be rebuilt
// from config and someone has to make an admin call by hand.
//
// The assertion is an actual direct-grant login, not a read-back of the
// credential list. Keycloak stores a malformed secret happily; only
// authenticating with it shows the seeding was right.
func TestIntegrationUserTOTPCredential(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const secret = "PROVISIONERSEEDEDSECRET1"

	configYAML := `
realms:
  - realm: "totp-realm"
    enabled: true
    clients:
      - clientId: "cli"
        enabled: true
        publicClient: true
        standardFlowEnabled: false
        directAccessGrantsEnabled: true
    users:
      - username: "bob"
        enabled: true
        password: "pw"
        # A complete profile: Keycloak's declarative user profile makes
        # firstName and lastName required, and an incomplete one fails the
        # login with "Account is not fully set up", which reads like a
        # credential problem and is not one.
        email: "bob@totp.test"
        emailVerified: true
        firstName: "Bob"
        lastName: "Example"
        credentials:
          - type: "otp"
            label: "seeded"
            secret: "` + secret + `"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	users, err := kc.GetUsers(ctx, "totp-realm", "bob")
	if err != nil || len(users) == 0 {
		t.Fatalf("bob not found: %v", err)
	}
	userID := users[0]["id"].(string)

	creds, err := kc.GetUserCredentials(ctx, "totp-realm", userID)
	if err != nil {
		t.Fatal(err)
	}
	if got := credentialTypes(creds); len(got) != 2 {
		t.Fatalf("expected a password and an otp credential, got %v", got)
	}

	// Password alone must now fail. Keycloak reports the missing second factor
	// as "Invalid user credentials", which is misleading but is what it says.
	if _, err := directGrant(t, sharedBaseURL, "totp-realm", "bob", "pw", ""); err == nil {
		t.Error("password alone should not authenticate once a TOTP credential exists")
	}

	token, err := directGrant(t, sharedBaseURL, "totp-realm", "bob", "pw", totpCode(secret))
	if err != nil {
		t.Fatalf("password plus the seeded TOTP code must authenticate: %v", err)
	}
	if token == "" {
		t.Error("expected an access token")
	}

	// Second run: the credentials array on a user update appends rather than
	// reconciling, so re-sending a credential the user already holds would
	// leave two.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	creds, err = kc.GetUserCredentials(ctx, "totp-realm", userID)
	if err != nil {
		t.Fatal(err)
	}
	if got := credentialTypes(creds); len(got) != 2 {
		t.Errorf("a second run must not add another credential, got %v", got)
	}
}

func credentialTypes(creds []map[string]any) []string {
	var out []string
	for _, c := range creds {
		t, _ := c["type"].(string)
		out = append(out, t)
	}

	return out
}

// directGrant performs a password grant, optionally with a TOTP code.
func directGrant(t *testing.T, baseURL, realm, username, password, totp string) (string, error) {
	t.Helper()

	form := url.Values{
		"client_id":  {"cli"},
		"grant_type": {"password"},
		"username":   {username},
		"password":   {password},
	}
	if totp != "" {
		form.Set("totp", totp)
	}

	endpoint := baseURL + "/realms/" + realm + "/protocol/openid-connect/token"

	resp, err := http.PostForm(endpoint, form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}

	if token, ok := body["access_token"].(string); ok {
		return token, nil
	}

	return "", fmt.Errorf("no token: %v", body["error_description"])
}

// TestIntegrationClientDefaultAcrValues proves the encoding is the one Keycloak
// accepts. That is the whole point of the typed field: written by hand through
// the generic attributes map, a JSON array is rejected with a message about the
// ACR-to-LoA map rather than about encoding, which sends you looking in the
// wrong place.
func TestIntegrationClientDefaultAcrValues(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "acrdefaults-realm"
    enabled: true
    acrLoaMap:
      gold: 2
      silver: 1
    clients:
      - clientId: "acrdefaults-app"
        enabled: true
        defaultAcrValues:
          - "gold"
          - "silver"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	clients, err := kc.GetClients(ctx, "acrdefaults-realm", "acrdefaults-app")
	if err != nil || len(clients) == 0 {
		t.Fatalf("acr-app not found: %v", err)
	}

	attrs, _ := clients[0]["attributes"].(map[string]any)
	if got := attrs["default.acr.values"]; got != "gold##silver" {
		t.Errorf("default.acr.values = %v, want gold##silver", got)
	}

	// Re-running must not disturb it.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

// TestIntegrationClientDefaultAcrValuesRejectedByServer records why the config
// checks the values itself. Keycloak's refusal names neither the offending
// value nor what it would accept.
func TestIntegrationClientDefaultAcrValuesRejectedByServer(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	// Bypass the config check by writing the attribute by hand, the way someone
	// would before the typed field existed.
	configYAML := `
realms:
  - realm: "acr-reject-realm"
    enabled: true
    acrLoaMap:
      gold: 2
    clients:
      - clientId: "bad-acrdefaults-app"
        enabled: true
        attributes:
          default.acr.values: "[\"standard\"]"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	err = provisioner.New(kc, cfg).Run(context.Background())
	if err == nil {
		t.Fatal("expected Keycloak to reject an unknown ACR value")
	}
	if !strings.Contains(err.Error(), "ACR") {
		t.Errorf("expected the server's ACR complaint, got: %v", err)
	}

	t.Logf("Keycloak's message, which names neither the value nor the alternatives: %v", err)
}

// TestIntegrationClientScopeMappings proves the whole point of the field
// against a live server: with fullScopeAllowed false, a client's scope mappings
// decide both which roles its tokens carry and which audiences it may request,
// and nothing else becomes reachable.
//
// Measured on 26.6, an exchange asks for an audience the requesting client has
// no scope on and is refused with "Requested audience not available". That is
// what a narrowed client without scope mappings hits on every downstream call,
// so the declared mapping is the only thing standing between fullScopeAllowed:
// false and a client that can reach nothing.
func TestIntegrationClientScopeMappings(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const realm = "scope-mappings-realm"

	configYAML := `
realms:
  - realm: "scope-mappings-realm"
    enabled: true
    clients:
      - clientId: "bff"
        enabled: true
        publicClient: false
        secret: "bff-secret"
        directAccessGrantsEnabled: true
        standardTokenExchangeEnabled: true
        fullScopeAllowed: false
        scopeMappings:
          clients:
            sandbox-ledger:
              - "reader"
      - clientId: "sandbox-ledger"
        enabled: true
        clientRoles:
          - name: "reader"
      - clientId: "sandbox-document"
        enabled: true
        clientRoles:
          - name: "reader"
    users:
      - username: "alice"
        enabled: true
        password: "alice-pw"
        email: "alice@scope.test"
        emailVerified: true
        firstName: "Alice"
        lastName: "Example"
        roles:
          clients:
            sandbox-ledger:
              - "reader"
            sandbox-document:
              - "reader"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	subject := confidentialPasswordGrant(t, realm, "bff", "bff-secret", "alice", "alice-pw")

	// The declared audience is reachable, and the exchanged token carries the
	// role: an audience without roles behind it authorises nothing downstream.
	exchanged, err := tokenExchange(t, realm, "bff", "bff-secret", subject, "sandbox-ledger")
	if err != nil {
		t.Fatalf("exchange for the declared audience must succeed: %v", err)
	}
	if aud := jwtClaim(t, exchanged, "aud"); aud != "sandbox-ledger" {
		t.Errorf("aud = %v, want sandbox-ledger", aud)
	}
	if roles := ledgerRoles(t, exchanged); len(roles) != 1 || roles[0] != "reader" {
		t.Errorf("resource_access for sandbox-ledger = %v, want [reader]", roles)
	}

	// Alice holds sandbox-document's reader too, so only the missing scope
	// mapping keeps it out. This is the narrowing the field exists for.
	if _, err := tokenExchange(t, realm, "bff", "bff-secret", subject, "sandbox-document"); err == nil {
		t.Error("an audience the client has no scope on must stay unreachable")
	}

	// Second run: additive means an already-mapped role is not re-posted, and
	// nothing about the scope changes.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("second run failed: %v", err)
	}

	bffUUID := clientUUID(t, kc, realm, "bff")
	ledgerUUID := clientUUID(t, kc, realm, "sandbox-ledger")

	mapped, err := kc.GetClientScopeMappings(ctx, realm, client.ScopeOwnerClients, bffUUID, ledgerUUID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mapped) != 1 || mapped[0]["name"] != "reader" {
		t.Errorf("scope mappings after two runs = %v, want exactly one reader", mapped)
	}
}

// TestIntegrationClientScopeScopeMappings covers the other owner: the roles are
// declared once on a client scope, and every client the scope is attached to
// gets them. Keycloak treats a role reached this way exactly like one mapped on
// the client itself — verified on 26.6 — which is what makes the client scope
// the reusable unit for a per-audience grant.
func TestIntegrationClientScopeScopeMappings(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const realm = "scope-scope-mappings-realm"

	configYAML := `
realms:
  - realm: "scope-scope-mappings-realm"
    enabled: true
    clientScopes:
      - name: "ledger-access"
        scopeMappings:
          clients:
            sandbox-ledger:
              - "reader"
    clients:
      - clientId: "bff"
        enabled: true
        publicClient: false
        secret: "bff-secret"
        directAccessGrantsEnabled: true
        standardTokenExchangeEnabled: true
        fullScopeAllowed: false
        defaultClientScopes:
          - "ledger-access"
      - clientId: "sandbox-ledger"
        enabled: true
        clientRoles:
          - name: "reader"
    users:
      - username: "alice"
        enabled: true
        password: "alice-pw"
        email: "alice@scope.test"
        emailVerified: true
        firstName: "Alice"
        lastName: "Example"
        roles:
          clients:
            sandbox-ledger:
              - "reader"
`
	cfgPath := writeTestConfig(t, configYAML)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	subject := confidentialPasswordGrant(t, realm, "bff", "bff-secret", "alice", "alice-pw")

	exchanged, err := tokenExchange(t, realm, "bff", "bff-secret", subject, "sandbox-ledger")
	if err != nil {
		t.Fatalf("a role reached through the client scope must make the audience reachable: %v", err)
	}
	if roles := ledgerRoles(t, exchanged); len(roles) != 1 || roles[0] != "reader" {
		t.Errorf("resource_access for sandbox-ledger = %v, want [reader]", roles)
	}
}

// confidentialPasswordGrant authenticates a user at a confidential client,
// which directGrant cannot do: it uses a public client and sends no secret.
func confidentialPasswordGrant(t *testing.T, realm, clientID, secret, username, password string) string {
	t.Helper()

	form := url.Values{
		"client_id":     {clientID},
		"client_secret": {secret},
		"grant_type":    {"password"},
		"username":      {username},
		"password":      {password},
		"scope":         {"openid"},
	}

	token, err := postTokenEndpoint(t, realm, form)
	if err != nil {
		t.Fatalf("password grant for %q at %q: %v", username, clientID, err)
	}

	return token
}

// tokenExchange performs an RFC 8693 exchange of subjectToken for a token
// addressed to audience.
func tokenExchange(t *testing.T, realm, clientID, secret, subjectToken, audience string) (string, error) {
	t.Helper()

	return postTokenEndpoint(t, realm, url.Values{
		"client_id":          {clientID},
		"client_secret":      {secret},
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {subjectToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"audience":           {audience},
	})
}

func postTokenEndpoint(t *testing.T, realm string, form url.Values) (string, error) {
	t.Helper()

	resp, err := http.PostForm(sharedBaseURL+"/realms/"+realm+"/protocol/openid-connect/token", form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}

	if token, ok := body["access_token"].(string); ok {
		return token, nil
	}

	return "", fmt.Errorf("%v: %v", body["error"], body["error_description"])
}

// jwtClaim returns one claim of an access token. The signature is not checked:
// the test asks what Keycloak put in the token, not whether it is valid.
func jwtClaim(t *testing.T, token, claim string) any {
	t.Helper()

	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		t.Fatalf("not a JWT: %q", token)
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decoding JWT payload: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshalling JWT payload: %v", err)
	}

	return payload[claim]
}

// ledgerRoles returns the roles the token carries for sandbox-ledger. An
// audience with no roles behind it authorises nothing, so the tests assert on
// the roles rather than on the aud claim alone.
func ledgerRoles(t *testing.T, token string) []string {
	t.Helper()

	access, ok := jwtClaim(t, token, "resource_access").(map[string]any)
	if !ok {
		return nil
	}

	entry, ok := access["sandbox-ledger"].(map[string]any)
	if !ok {
		return nil
	}

	raw, _ := entry["roles"].([]any)

	roles := make([]string, 0, len(raw))
	for _, r := range raw {
		roles = append(roles, fmt.Sprint(r))
	}

	return roles
}

func clientUUID(t *testing.T, kc *client.Client, realm, clientID string) string {
	t.Helper()

	clients, err := kc.GetClients(context.Background(), realm, clientID)
	if err != nil || len(clients) == 0 {
		t.Fatalf("client %q not found: %v", clientID, err)
	}

	return clients[0]["id"].(string)
}

// TestIntegrationDeclaredScopesKeepBuiltIns pins the create path against the
// trap that made client scope role mappings look broken: Keycloak reads
// defaultClientScopes in a client representation as the complete list and
// attaches nothing else, so a client naming one scope used to lose the realm's
// defaults — "roles" among them, the scope that emits resource_access. The
// client's tokens then carried no roles at all, whatever its scope mappings
// said.
//
// The provisioner therefore leaves both lists out of the client body and
// attaches them afterwards, additively. This asserts the built-in scopes are
// still there alongside the declared one.
func TestIntegrationDeclaredScopesKeepBuiltIns(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	const realm = "declared-scopes-realm"

	configYAML := `
realms:
  - realm: "declared-scopes-realm"
    enabled: true
    clientScopes:
      - name: "ledger-access"
    clients:
      - clientId: "bff"
        enabled: true
        defaultClientScopes:
          - "ledger-access"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}

	assigned, err := kc.GetClientScopeAssignments(ctx, realm, clientUUID(t, kc, realm, "bff"), client.ClientScopeDefault)
	if err != nil {
		t.Fatal(err)
	}

	names := nameSetOf(assigned)
	if !names["ledger-access"] {
		t.Error("the declared scope must be attached")
	}
	// "roles" is the one that matters — without it a token has no
	// resource_access — but a client losing "basic" or "profile" is just as
	// silent, so all three are pinned.
	for _, builtIn := range []string{"roles", "basic", "profile"} {
		if !names[builtIn] {
			t.Errorf("built-in default scope %q must survive declaring a scope, got %v", builtIn, sortedNames(names))
		}
	}
}

func nameSetOf(items []map[string]any) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		if name, ok := item["name"].(string); ok {
			out[name] = true
		}
	}

	return out
}

func sortedNames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)

	return out
}

// TestIntegrationManagementPermissions applies a fine-grained token-exchange
// permission against a real Keycloak and reads the result back through the
// admin API.
//
// It needs a container of its own: admin-fine-grained-authz:v1 switches the v2
// permission model off, which the rest of the suite must not run under.
func TestIntegrationManagementPermissions(t *testing.T) {
	kc, cleanup := setupKeycloakWithFeatures(t, "admin-fine-grained-authz:v1")
	defer cleanup()

	ctx := context.Background()
	const realm = "fgap-realm"

	configYAML := `
realms:
  - realm: "fgap-realm"
    enabled: true
    clients:
      - clientId: "sandbox-router"
        enabled: true
        publicClient: false
        secret: "router-secret"
        managementPermissions:
          enabled: true
          scopes:
            token-exchange:
              clients:
                - "sandbox-bff"
      - clientId: "sandbox-bff"
        enabled: true
        publicClient: false
        secret: "bff-secret"
      - clientId: "sandbox-legacy"
        enabled: true
        publicClient: false
        secret: "legacy-secret"
`
	cfgPath := writeTestConfig(t, configYAML)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	// The compat check must pass with the feature on; it is what would
	// otherwise refuse the run.
	if err := compat.Verify(ctx, kc, cfg); err != nil {
		t.Fatalf("compat check refused a config the server supports: %v", err)
	}

	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("provisioning run failed: %v", err)
	}

	clientUUID := func(clientID string) string {
		t.Helper()

		clients, err := kc.GetClients(ctx, realm, clientID)
		if err != nil {
			t.Fatalf("getting client %q: %v", clientID, err)
		}
		if len(clients) == 0 {
			t.Fatalf("client %q not found", clientID)
		}

		return clients[0]["id"].(string)
	}

	routerUUID := clientUUID("sandbox-router")
	bffUUID := clientUUID("sandbox-bff")
	legacyUUID := clientUUID("sandbox-legacy")
	realmMgmtUUID := clientUUID("realm-management")

	const policyName = "keycloak-provisioner.token-exchange.sandbox-router"

	// grantedClients returns the clients the provisioner's policy names, read
	// back from the server.
	grantedClients := func() []string {
		t.Helper()

		policies, err := kc.GetAuthzClientPolicies(ctx, realm, realmMgmtUUID, policyName)
		if err != nil {
			t.Fatalf("searching policies: %v", err)
		}

		for _, p := range policies {
			if p["name"] != policyName {
				continue
			}

			var out []string
			for _, c := range p["clients"].([]any) {
				out = append(out, c.(string))
			}

			sort.Strings(out)

			return out
		}

		t.Fatalf("policy %q not found; got %v", policyName, policies)

		return nil
	}

	// tokenExchangePermissionID reads the permission the policy must be
	// attached to.
	tokenExchangePermissionID := func() string {
		t.Helper()

		perms, err := kc.GetClientManagementPermissions(ctx, realm, routerUUID)
		if err != nil {
			t.Fatalf("reading management permissions: %v", err)
		}
		if enabled, _ := perms["enabled"].(bool); !enabled {
			t.Fatal("fine-grained permissions were not enabled on the target client")
		}

		scopes, ok := perms["scopePermissions"].(map[string]any)
		if !ok {
			t.Fatalf("no scopePermissions in %v", perms)
		}

		return scopes["token-exchange"].(string)
	}

	attachedPolicyNames := func() []string {
		t.Helper()

		associated, err := kc.GetAuthzAssociatedPolicies(ctx, realm, realmMgmtUUID, tokenExchangePermissionID())
		if err != nil {
			t.Fatalf("reading associated policies: %v", err)
		}

		var names []string
		for _, a := range associated {
			names = append(names, a["name"].(string))
		}

		sort.Strings(names)

		return names
	}

	if got := grantedClients(); len(got) != 1 || got[0] != bffUUID {
		t.Errorf("policy clients = %v, want [%s] (sandbox-bff)", got, bffUUID)
	}

	if got := attachedPolicyNames(); len(got) != 1 || got[0] != policyName {
		t.Errorf("attached policies = %v, want [%s]", got, policyName)
	}

	// A permission carrying more than one policy grants only under AFFIRMATIVE.
	perm, err := kc.GetAuthzScopePermission(ctx, realm, realmMgmtUUID, tokenExchangePermissionID())
	if err != nil {
		t.Fatalf("reading scope permission: %v", err)
	}
	if perm["decisionStrategy"] != "AFFIRMATIVE" {
		t.Errorf("decisionStrategy = %v, want AFFIRMATIVE", perm["decisionStrategy"])
	}

	// Re-running must not change anything.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("idempotent re-run failed: %v", err)
	}

	if got := grantedClients(); len(got) != 1 || got[0] != bffUUID {
		t.Errorf("after re-run, policy clients = %v, want [%s]", got, bffUUID)
	}
	if got := attachedPolicyNames(); len(got) != 1 {
		t.Errorf("after re-run, attached policies = %v, want exactly one", got)
	}

	// Widening the config adds a grantee.
	widened := strings.Replace(configYAML,
		"                - \"sandbox-bff\"",
		"                - \"sandbox-bff\"\n                - \"sandbox-legacy\"", 1)

	widenedCfg, err := config.Load(writeTestConfig(t, widened))
	if err != nil {
		t.Fatalf("loading widened config: %v", err)
	}
	if err := provisioner.New(kc, widenedCfg).Run(ctx); err != nil {
		t.Fatalf("widened run failed: %v", err)
	}

	want := []string{bffUUID, legacyUUID}
	sort.Strings(want)

	if got := grantedClients(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("after widening, policy clients = %v, want %v", got, want)
	}

	// Narrowing it back withdraws the grant. This is the property the config
	// shape exists for: a permission that could only grow would leave
	// impersonation rights that no edit could take back.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("narrowed run failed: %v", err)
	}

	if got := grantedClients(); len(got) != 1 || got[0] != bffUUID {
		t.Errorf("after narrowing, policy clients = %v, want only [%s]", got, bffUUID)
	}
}

// TestIntegrationManagementPermissionsRefusedWithoutFeature pins the pre-flight
// check. Without admin-fine-grained-authz:v1 the API answers 501 with a body
// naming neither the feature nor the flag, so the run must be refused before
// anything is written rather than failing partway through.
func TestIntegrationManagementPermissionsRefusedWithoutFeature(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	configYAML := `
realms:
  - realm: "fgap-refused-realm"
    enabled: true
    clients:
      - clientId: "target"
        enabled: true
        managementPermissions:
          scopes:
            token-exchange:
              clients:
                - "target"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	err = compat.Verify(context.Background(), kc, cfg)
	if err == nil {
		t.Fatal("expected the config to be refused without the server feature")
	}

	// The message has to carry the flag: Keycloak's own error names neither the
	// feature nor how to turn it on.
	if !strings.Contains(err.Error(), "--features=admin-fine-grained-authz:v1") {
		t.Errorf("error should name the flag to add, got: %v", err)
	}
}

// TestIntegrationOrganizationIdentityProviderDomain provisions an
// organization-linked provider carrying kc.org.domain and runs twice.
//
// The second run is the one that matters. Keycloak validates kc.org.domain only
// against a provider already associated with an organization, and the
// provisioner creates providers before it makes the association — so the first
// run writes the provider unlinked and unvalidated, and only a re-run exercises
// the rule. A config that passes here passes on every subsequent run too.
//
// Config validation compares the domain exactly, matching what Keycloak does;
// TestIntegrationOrganizationDomainIsCaseSensitive below is what establishes
// that. Here the cases match, which is the configuration a user should write.
func TestIntegrationOrganizationIdentityProviderDomain(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()
	const realm = "org-idp-domain-realm"

	configYAML := `
realms:
  - realm: "org-idp-domain-realm"
    enabled: true
    organizationsEnabled: true
    identityProviders:
      - alias: "corp"
        providerId: "oidc"
        config:
          clientId: "kc"
          clientSecret: "secret"
          authorizationUrl: "https://idp.example.com/auth"
          tokenUrl: "https://idp.example.com/token"
          kc.org.domain: "acme.com"
          kc.org.broker.public: "true"
          kc.org.broker.redirect.mode.email-matches: "true"
    organizations:
      - name: "acme"
        domains:
          - name: "acme.com"
        identityProviders:
          - "corp"
`
	cfg, err := config.Load(writeTestConfig(t, configYAML))
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("first run failed: %v", err)
	}

	providerConfig := func() map[string]any {
		t.Helper()

		idps, err := kc.GetIdentityProviders(ctx, realm)
		if err != nil {
			t.Fatalf("listing identity providers: %v", err)
		}

		for _, idp := range idps {
			if idp["alias"] == "corp" {
				c, _ := idp["config"].(map[string]any)

				return c
			}
		}

		t.Fatal("identity provider \"corp\" not found")

		return nil
	}

	got := providerConfig()
	for key, want := range map[string]string{
		"kc.org.domain":                             "acme.com",
		"kc.org.broker.public":                      "true",
		"kc.org.broker.redirect.mode.email-matches": "true",
	} {
		if got[key] != want {
			t.Errorf("config[%q] = %v, want %q", key, got[key], want)
		}
	}

	// The provider must actually be linked, or the re-run below would prove
	// nothing: the validation this test exists for only applies once it is.
	linked, err := kc.GetOrganizationIdentityProviders(ctx, realm, organizationIDByName(t, kc, realm, "acme"))
	if err != nil {
		t.Fatalf("listing the organization's identity providers: %v", err)
	}
	if len(linked) != 1 || linked[0]["alias"] != "corp" {
		t.Fatalf("provider was not linked to the organization: %v", linked)
	}

	// The provider is linked now, so this run updates a linked provider — the
	// path that rejects a domain the organization does not have.
	if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
		t.Fatalf("re-run failed: %v", err)
	}

	if got := providerConfig(); got["kc.org.domain"] != "acme.com" {
		t.Errorf("after re-run, kc.org.domain = %v", got["kc.org.domain"])
	}
}

// organizationIDByName resolves an organization's UUID for assertions.
func organizationIDByName(t *testing.T, kc *client.Client, realm, name string) string {
	t.Helper()

	orgs, err := kc.GetOrganizations(context.Background(), realm, name)
	if err != nil {
		t.Fatalf("searching organizations: %v", err)
	}
	if len(orgs) == 0 {
		t.Fatalf("organization %q not found", name)
	}

	id, ok := orgs[0]["id"].(string)
	if !ok {
		t.Fatalf("organization %q: missing or invalid id in response", name)
	}

	return id
}

// TestIntegrationOrganizationDomainIsCaseSensitive records the server behaviour
// that config validation's exact comparison depends on.
//
// It drives the admin client directly rather than provisioning, because the
// config this asserts about is one config validation now refuses — which is the
// point, and also why the reason has to be pinned somewhere the validator
// cannot simply agree with itself. If a future Keycloak starts comparing domain
// names case-insensitively, this test fails and organizationHasDomain can be
// relaxed.
func TestIntegrationOrganizationDomainIsCaseSensitive(t *testing.T) {
	kc, cleanup := setupKeycloak(t)
	defer cleanup()

	ctx := context.Background()
	const realm = "org-domain-case-realm"

	if err := kc.CreateRealm(ctx, map[string]any{
		"realm": realm, "enabled": true, "organizationsEnabled": true,
	}); err != nil {
		t.Fatalf("creating realm: %v", err)
	}

	if err := kc.CreateIdentityProvider(ctx, realm, map[string]any{
		"alias": "corp", "providerId": "oidc", "enabled": true,
		"config": map[string]any{
			"clientId": "kc", "clientSecret": "secret",
			"authorizationUrl": "https://idp.example.com/auth",
			"tokenUrl":         "https://idp.example.com/token",
		},
	}); err != nil {
		t.Fatalf("creating identity provider: %v", err)
	}

	if _, err := kc.CreateOrganization(ctx, realm, map[string]any{
		"name": "acme", "alias": "acme",
		"domains": []map[string]any{{"name": "acme.com"}},
	}); err != nil {
		t.Fatalf("creating organization: %v", err)
	}

	orgID := organizationIDByName(t, kc, realm, "acme")

	if err := kc.AddOrganizationIdentityProvider(ctx, realm, orgID, "corp"); err != nil {
		t.Fatalf("linking identity provider: %v", err)
	}

	update := func(domain string) error {
		idps, err := kc.GetIdentityProviders(ctx, realm)
		if err != nil {
			t.Fatalf("listing identity providers: %v", err)
		}

		for _, idp := range idps {
			if idp["alias"] != "corp" {
				continue
			}

			body := map[string]any{}
			for k, v := range idp {
				body[k] = v
			}
			delete(body, "internalId")
			delete(body, "organizationId")
			delete(body, "types")

			cfg, _ := body["config"].(map[string]any)
			next := map[string]any{}
			for k, v := range cfg {
				next[k] = v
			}
			next["kc.org.domain"] = domain
			body["config"] = next

			return kc.UpdateIdentityProvider(ctx, realm, "corp", body)
		}

		t.Fatal("identity provider \"corp\" not found")

		return nil
	}

	if err := update("acme.com"); err != nil {
		t.Fatalf("the organization's own domain should be accepted: %v", err)
	}

	err := update("ACME.com")
	if err == nil {
		t.Fatal("Keycloak accepted a domain differing only in case; " +
			"organizationHasDomain in internal/config can be relaxed to compare case-insensitively")
	}

	if !strings.Contains(err.Error(), "Domain does not match any domain from the organization") {
		t.Errorf("unexpected refusal: %v", err)
	}
}
