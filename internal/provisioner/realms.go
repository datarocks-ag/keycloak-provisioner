package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	"keycloak-provisioner/internal/config"
)

func (p *Provisioner) ensureRealm(ctx context.Context, realm config.Realm, strategy string) error {
	existing, err := p.client.GetRealm(ctx, realm.Realm)
	if err != nil {
		return err
	}

	if existing == nil {
		slog.Info("Creating realm", "realm", realm.Realm)

		body := buildRealmBody(realm, nil)
		if smtp := buildSmtpServer(realm.SmtpServer, nil); smtp != nil {
			body["smtpServer"] = smtp
		}

		return p.client.CreateRealm(ctx, body)
	}

	if strategy == "create" {
		slog.Info("Skipping existing realm (strategy=create)", "realm", realm.Realm)
		return nil
	}

	if err := checkDefaultLocaleKept(realm, existing); err != nil {
		return err
	}

	body := buildRealmBody(realm, existing)

	smtp, err := planSmtpServer(realm.SmtpServer, existing)
	if err != nil {
		return fmt.Errorf("realm %q: %w", realm.Realm, err)
	}
	if smtp != nil {
		body["smtpServer"] = smtp
	}

	slog.Info("Updating realm", "realm", realm.Realm, "changes", realmChanges(body, existing))

	return p.client.UpdateRealm(ctx, realm.Realm, body)
}

// checkDefaultLocaleKept refuses an update that narrows supportedLocales below
// the realm's current default locale without declaring a new one. Keycloak
// accepts a default outside the supported list and falls back silently, so
// the loader's check of a declared defaultLocale has to be repeated here
// against the server's. An empty list clears the locales and is let through:
// no default could be declared for it.
func checkDefaultLocaleKept(realm config.Realm, existing map[string]any) error {
	if len(realm.SupportedLocales) == 0 || realm.DefaultLocale != "" {
		return nil
	}

	current, _ := existing["defaultLocale"].(string)
	if current == "" || slices.Contains(realm.SupportedLocales, current) {
		return nil
	}

	return fmt.Errorf("realm %q: the current defaultLocale %q is not in the declared supportedLocales %v; "+
		"declare defaultLocale", realm.Realm, current, realm.SupportedLocales)
}

// buildRealmBody builds the realm representation to send to Keycloak. existing
// is the realm's current representation, or nil when the realm is being
// created; it is only read to merge attributes (see mergeAttributes).
func buildRealmBody(realm config.Realm, existing map[string]any) map[string]any {
	body := map[string]any{
		"realm": realm.Realm,
	}

	if realm.DisplayName != "" {
		body["displayName"] = realm.DisplayName
	}
	if realm.Enabled != nil {
		body["enabled"] = *realm.Enabled
	}
	if realm.SslRequired != "" {
		body["sslRequired"] = realm.SslRequired
	}
	if realm.LoginTheme != "" {
		body["loginTheme"] = realm.LoginTheme
	}
	if realm.RegistrationAllowed != nil {
		body["registrationAllowed"] = *realm.RegistrationAllowed
	}
	if realm.ResetPasswordAllowed != nil {
		body["resetPasswordAllowed"] = *realm.ResetPasswordAllowed
	}
	if realm.LoginWithEmailAllowed != nil {
		body["loginWithEmailAllowed"] = *realm.LoginWithEmailAllowed
	}
	if realm.BruteForceProtected != nil {
		body["bruteForceProtected"] = *realm.BruteForceProtected
	}
	if realm.OrganizationsEnabled != nil {
		body["organizationsEnabled"] = *realm.OrganizationsEnabled
	}
	// Keycloak updates each event setting only when the body carries it, so an
	// undeclared one keeps the realm's value.
	if realm.EventsEnabled != nil {
		body["eventsEnabled"] = *realm.EventsEnabled
	}
	if realm.EventsExpiration != nil {
		body["eventsExpiration"] = *realm.EventsExpiration
	}
	if realm.EnabledEventTypes != nil {
		body["enabledEventTypes"] = realm.EnabledEventTypes
	}
	if realm.AdminEventsEnabled != nil {
		body["adminEventsEnabled"] = *realm.AdminEventsEnabled
	}
	if realm.AdminEventsDetailsEnabled != nil {
		body["adminEventsDetailsEnabled"] = *realm.AdminEventsDetailsEnabled
	}
	if realm.PasswordPolicy != "" {
		body["passwordPolicy"] = realm.PasswordPolicy
	}
	if realm.InternationalizationEnabled != nil {
		body["internationalizationEnabled"] = *realm.InternationalizationEnabled
	}
	// Sent only when declared, so an empty list clears the realm's locales
	// and an omitted one keeps them.
	if realm.SupportedLocales != nil {
		body["supportedLocales"] = realm.SupportedLocales
	}
	if realm.DefaultLocale != "" {
		body["defaultLocale"] = realm.DefaultLocale
	}
	if attrs := buildRealmAttributes(realm, existing); len(attrs) > 0 {
		body["attributes"] = attrs
	}

	return body
}

// buildRealmAttributes merges the configured realm attributes over the realm's
// current attributes. Keycloak replaces the whole attribute map on update and
// stores several realm settings there, so sending only the configured keys
// would silently drop everything else.
//
// It returns nil when the config declares no attributes, so realms without an
// attributes block keep Keycloak's existing behaviour untouched.
func buildRealmAttributes(realm config.Realm, existing map[string]any) map[string]string {
	acrLoaMap := buildAcrLoaMapAttribute(realm.AcrLoaMap)
	if len(realm.Attributes) == 0 && acrLoaMap == "" {
		return nil
	}

	attrs := mergeAttributes(existing, realm.Attributes)
	if acrLoaMap != "" {
		attrs[acrLoaMapAttr] = acrLoaMap
	}

	return attrs
}

func (p *Provisioner) ensureMasterRealm(ctx context.Context, mr *config.MasterRealmConfig) error {
	if mr.SslRequired != "" {
		existing, err := p.client.GetRealm(ctx, "master")
		if err != nil {
			return fmt.Errorf("getting master realm: %w", err)
		}
		if existing == nil {
			return fmt.Errorf("master realm not found (unexpected)")
		}

		currentSsl, _ := existing["sslRequired"].(string)
		if currentSsl != mr.SslRequired {
			slog.Info("Updating master realm sslRequired", "from", currentSsl, "to", mr.SslRequired)
			body := map[string]any{
				"realm":       "master",
				"sslRequired": mr.SslRequired,
			}
			if err := p.client.UpdateRealm(ctx, "master", body); err != nil {
				return fmt.Errorf("updating master realm: %w", err)
			}
		} else {
			slog.Info("Master realm sslRequired already set", "value", currentSsl)
		}
	}

	return nil
}

// replacedObjects are the realm fields Keycloak replaces as a whole on update,
// so a key the body leaves out is removed from the realm. Other object fields
// (attributes) are merged before sending and lose nothing.
var replacedObjects = map[string]bool{"smtpServer": true}

// realmChanges lists, sorted, the fields of a realm update that differ from
// the realm's current representation, so the log and a dry run say what an
// update actually changes rather than only that one is sent.
//
// Object fields (attributes, smtpServer) are compared key by key and reported
// as "field.key". Lists are compared as sets: Keycloak returns
// supportedLocales in no fixed order. The SMTP password always shows as
// changed when declared, since the stored one cannot be read back. A key of a
// replaced object that the update leaves out is reported as
// "field.key (removed)", e.g. the SMTP secrets dropped when auth is turned off.
func realmChanges(body, existing map[string]any) []string {
	changes := []string{}

	for key, value := range body {
		if key == "realm" {
			continue
		}

		want := normalizeJSON(value)
		have := existing[key]

		if wantObj, ok := want.(map[string]any); ok {
			haveObj, _ := have.(map[string]any)
			for sub, v := range wantObj {
				if !sameJSONValue(v, haveObj[sub]) {
					changes = append(changes, key+"."+sub)
				}
			}

			if replacedObjects[key] {
				for sub := range haveObj {
					if _, kept := wantObj[sub]; !kept {
						changes = append(changes, key+"."+sub+" (removed)")
					}
				}
			}

			continue
		}

		if !sameJSONValue(want, have) {
			changes = append(changes, key)
		}
	}

	slices.Sort(changes)

	return changes
}

// normalizeJSON round-trips a value through JSON, so a value built in Go
// compares equal to the same value decoded from a Keycloak response.
func normalizeJSON(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		return v
	}

	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return v
	}

	return out
}

// sameJSONValue compares two JSON-decoded values, treating lists as sets and
// an absent list as an empty one.
func sameJSONValue(want, have any) bool {
	wantList, wantIsList := want.([]any)
	haveList, haveIsList := have.([]any)

	if wantIsList && (haveIsList || have == nil) {
		return slices.Equal(sortedStrings(wantList), sortedStrings(haveList))
	}

	return reflect.DeepEqual(want, have)
}

func sortedStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, fmt.Sprint(v))
	}

	slices.Sort(out)

	return out
}
