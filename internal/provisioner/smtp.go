package provisioner

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"keycloak-provisioner/internal/config"
)

const (
	smtpPasswordKey    = "password"
	smtpTokenSecretKey = "authTokenClientSecret"
)

// buildSmtpServer merges the configured mail settings over current, the
// realm's smtpServer map as Keycloak returns it (nil for a new realm). It
// returns nil when the config declares no mail settings.
func buildSmtpServer(cfg *config.SmtpServer, current map[string]string) map[string]string {
	if cfg == nil {
		return nil
	}

	merged := maps.Clone(current)
	if merged == nil {
		merged = map[string]string{}
	}

	set := func(key, value string) {
		if value != "" {
			merged[key] = value
		}
	}
	setBool := func(key string, value *bool) {
		if value != nil {
			merged[key] = strconv.FormatBool(*value)
		}
	}

	set("host", cfg.Host)
	set("port", cfg.Port)
	set("from", cfg.From)
	set("fromDisplayName", cfg.FromDisplayName)
	set("replyTo", cfg.ReplyTo)
	set("envelopeFrom", cfg.EnvelopeFrom)
	setBool("starttls", cfg.Starttls)
	setBool("ssl", cfg.Ssl)
	setBool("auth", cfg.Auth)
	set("user", cfg.User)
	set(smtpPasswordKey, cfg.Password)

	return merged
}

// planSmtpServer returns the smtpServer map to send in a realm update, or nil
// when the update must leave the realm's mail settings alone.
//
// Keycloak never returns a stored SMTP secret — the password, or the token
// client secret of OAuth2 token auth — only config.SmtpPasswordMask, and an
// update that omits a secret deletes it. Sending the mask back keeps it, but
// measured on Keycloak 26.8.2 only when every other field is unchanged;
// 26.6.4 keeps it either way. So, for a secret the server holds and the config
// does not supply:
//   - nothing changed: the map is not sent at all, which keeps every secret
//     on every version;
//   - the config turns authentication off (auth: false over a stored "true"):
//     the secret is dropped, since that is what turning it off means;
//   - anything else changed: the update is refused, since sending it would
//     leave the realm unable to send mail without anything reporting it.
func planSmtpServer(cfg *config.SmtpServer, existing map[string]any) (map[string]string, error) {
	if cfg == nil {
		return nil, nil
	}

	current := stringMap(existing["smtpServer"])
	merged := buildSmtpServer(cfg, current)

	changed := changedKeys(merged, current)
	if len(changed) == 0 {
		return nil, nil
	}

	unsupplied := unsuppliedSecrets(merged)
	if len(unsupplied) == 0 {
		return merged, nil
	}

	if turnsAuthOff(cfg, current) {
		for _, key := range unsupplied {
			delete(merged, key)
		}

		return merged, nil
	}

	hint := "declare smtpServer.password (e.g. through ${VAR}) to change these fields"
	if !slices.Equal(unsupplied, []string{smtpPasswordKey}) {
		hint = "only smtpServer.password can be declared; change these fields in the admin console instead"
	}

	return nil, fmt.Errorf("smtpServer: changing %v would make Keycloak discard the stored SMTP %s; %s",
		changed, strings.Join(unsupplied, " and "), hint)
}

// unsuppliedSecrets returns, sorted, the secrets in a merged smtpServer map
// that still hold the mask: secrets the server stores and uses that the
// config left alone.
//
// The token client secret only counts while the realm uses token
// authentication. Keycloak 26.6 and 26.8 delete it when the realm switches
// back to basic auth, but one that survived would not be in use, and guarding
// it would refuse every change, including a declared password.
func unsuppliedSecrets(merged map[string]string) []string {
	var keys []string

	if merged[smtpTokenSecretKey] == config.SmtpPasswordMask && merged["authType"] == "token" {
		keys = append(keys, smtpTokenSecretKey)
	}
	if merged[smtpPasswordKey] == config.SmtpPasswordMask {
		keys = append(keys, smtpPasswordKey)
	}

	slices.Sort(keys)

	return keys
}

// turnsAuthOff reports whether the config switches SMTP authentication from on
// to off. Only that switch drops secrets: Keycloak deletes them when auth goes
// off, so a realm whose auth is already off holds none, and one that did
// would have them kept rather than dropped as a side effect of another change.
func turnsAuthOff(cfg *config.SmtpServer, current map[string]string) bool {
	return cfg.Auth != nil && !*cfg.Auth && current["auth"] == "true"
}

// stringMap converts a JSON object of strings, as Keycloak returns smtpServer,
// into a map. Non-string values are dropped; Keycloak stores none.
func stringMap(v any) map[string]string {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}

	out := make(map[string]string, len(obj))
	for k, val := range obj {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}

	return out
}

// changedKeys returns, sorted, the keys whose value differs between want and
// have.
func changedKeys(want, have map[string]string) []string {
	var changed []string

	for k, v := range want {
		if cur, ok := have[k]; !ok || cur != v {
			changed = append(changed, k)
		}
	}

	slices.Sort(changed)

	return changed
}
