//go:build integration

package provisioner_test

import (
	"context"
	"strings"
	"testing"

	"keycloak-provisioner/internal/client"
	"keycloak-provisioner/internal/config"
	"keycloak-provisioner/internal/provisioner"
)

// TestIntegrationDryRunGrantsBuiltInRolesOfNewRealm: a dry run of a realm that
// does not exist yet must treat Keycloak's built-in clients and roles as
// present, as the real run finds them. Found seeding eldas-portal: granting
// realm-management's manage-users failed the dry run while the run succeeded.
func TestIntegrationDryRunGrantsBuiltInRolesOfNewRealm(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		yaml := `
realms:
  - realm: "builtin-dryrun-realm"
    clients:
      - clientId: "migration-admin-cli"
        serviceAccountsEnabled: true
        serviceAccountRoles:
          realm: ["offline_access"]
          clients:
            realm-management: ["manage-users", "view-realm", "realm-admin"]
    users:
      - username: "portal-admin"
        roles:
          realm: ["uma_authorization", "default-roles-builtin-dryrun-realm"]
          clients:
            realm-management: ["realm-admin"]
            account: ["manage-account"]
            broker: ["read-token"]
`
		cfg, err := config.Load(writeTestConfig(t, yaml))
		if err != nil {
			t.Fatalf("loading config: %v", err)
		}

		ctx := context.Background()
		if err := provisioner.New(provisioner.NewDryRunAdapter(kc), cfg).Run(ctx); err != nil {
			t.Fatalf("dry run: %v", err)
		}
		if realm, _ := kc.GetRealm(ctx, "builtin-dryrun-realm"); realm != nil {
			t.Fatal("the dry run created the realm")
		}

		// The real run agrees.
		if err := provisioner.New(kc, cfg).Run(ctx); err != nil {
			t.Fatalf("real run: %v", err)
		}
	})
}

// TestIntegrationDryRunRejectsUnknownRoleOfNewRealm: only roles Keycloak
// actually creates are treated as present; a typo still fails the dry run.
func TestIntegrationDryRunRejectsUnknownRoleOfNewRealm(t *testing.T) {
	forEachKeycloak(t, func(t *testing.T, kc *client.Client) {
		cfg, err := config.Load(writeTestConfig(t, `
realms:
  - realm: "builtin-typo-realm"
    users:
      - username: "someone"
        roles:
          clients:
            realm-management: ["manage-user"]
`))
		if err != nil {
			t.Fatalf("loading config: %v", err)
		}

		err = provisioner.New(provisioner.NewDryRunAdapter(kc), cfg).Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), `"manage-user" not found`) {
			t.Fatalf("expected the dry run to report the unknown role, got %v", err)
		}
	})
}
