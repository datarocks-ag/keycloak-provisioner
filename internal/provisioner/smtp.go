package provisioner

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"keycloak-provisioner/internal/config"
)

const smtpPasswordKey = "password"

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
// Keycloak never returns the stored password, only config.SmtpPasswordMask,
// and an update that omits the password deletes it. Sending the mask back
// keeps it, but measured on Keycloak 26.8.2 only when every other field is
// unchanged; 26.6.4 keeps it either way. So when the config leaves the
// password out:
//   - nothing else changed: the map is not sent at all, which keeps the
//     password on every version;
//   - something changed and the server holds a password: the update is
//     refused, since sending it would leave the realm unable to send mail
//     without anything reporting it.
func planSmtpServer(cfg *config.SmtpServer, existing map[string]any) (map[string]string, error) {
	if cfg == nil {
		return nil, nil
	}

	current := stringMap(existing["smtpServer"])
	merged := buildSmtpServer(cfg, current)

	if cfg.Password != "" {
		return merged, nil
	}

	changed := changedKeys(merged, current, smtpPasswordKey)
	if len(changed) == 0 {
		return nil, nil
	}

	if _, held := current[smtpPasswordKey]; held {
		return nil, fmt.Errorf(
			"smtpServer: changing %v would make Keycloak discard the stored SMTP password; "+
				"declare smtpServer.password (e.g. through ${VAR}) to change these fields", changed)
	}

	return merged, nil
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
// have, ignoring the given keys.
func changedKeys(want, have map[string]string, ignore ...string) []string {
	var changed []string

	for k, v := range want {
		if slices.Contains(ignore, k) {
			continue
		}
		if cur, ok := have[k]; !ok || cur != v {
			changed = append(changed, k)
		}
	}

	slices.Sort(changed)

	return changed
}
