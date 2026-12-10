package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/iniznet/nightpost/internal/store"
)

// The store keeps a channel's vendor fields as opaque JSON and a rule's trigger
// parameters the same way. These helpers are the one place that boundary is
// crossed, so a field added to a channel type is a JSON change and never a
// migration.

// ChannelFromStore decodes one DB row into the sender-facing shape. The row owns
// the identity: id, name and type override anything the JSON blob claims, so a
// stale blob can never point a sender at another channel.
func ChannelFromStore(sc store.AlertChannel) (Channel, error) {
	var c Channel
	if raw := strings.TrimSpace(sc.ConfigJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return c, fmt.Errorf("channel %q config: %w", sc.Name, err)
		}
	}
	c.ID = strconv.FormatInt(sc.ID, 10)
	c.Name = sc.Name
	c.Type = sc.Type
	c.HourlyCap = sc.HourlyCap
	c.DailyCeiling = sc.DailyCeiling
	return c, nil
}

// RuleFromStore decodes one rule row. Identity and mute state come from the row;
// the trigger parameters come from params_json.
func RuleFromStore(sr store.AlertRule) (Rule, error) {
	r := Rule{Name: sr.Name, OrgID: sr.OrgID}
	if raw := strings.TrimSpace(sr.ParamsJSON); raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return r, fmt.Errorf("rule %q params: %w", sr.Name, err)
		}
	}
	if raw := strings.TrimSpace(sr.ProjectsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &r.Projects); err != nil {
			return r, fmt.Errorf("rule %q projects: %w", sr.Name, err)
		}
	}
	var ids []int64
	if raw := strings.TrimSpace(sr.ChannelIDsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return r, fmt.Errorf("rule %q channels: %w", sr.Name, err)
		}
	}
	r.Channels = make([]string, 0, len(ids))
	for _, id := range ids {
		r.Channels = append(r.Channels, strconv.FormatInt(id, 10))
	}
	r.Name, r.OrgID = sr.Name, sr.OrgID
	r.Type = sr.Type
	r.CooldownMinutes = sr.CooldownMinutes
	r.MutedUntil = sr.MutedUntil
	return r, nil
}

// ChannelToStore encodes a channel for persistence. The config blob carries only
// the vendor fields: the row owns id, name, type and the two caps.
func ChannelToStore(c Channel) (string, error) {
	blob := c
	blob.ID, blob.Name, blob.Type = "", "", ""
	blob.HourlyCap, blob.DailyCeiling = 0, 0
	raw, err := json.Marshal(blob)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// RuleParamsToStore encodes only the trigger parameters, so the row keeps a
// single owner for identity, channels and mute state.
func RuleParamsToStore(r Rule) (string, error) {
	blob := r
	blob.Name, blob.Type, blob.OrgID = "", "", 0
	blob.Projects, blob.Channels = nil, nil
	blob.CooldownMinutes, blob.MutedUntil = 0, 0
	raw, err := json.Marshal(blob)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// urlInError matches an http(s) URL, which is where a webhook secret, a bot token
// path segment, or an API key in a query string lives.
var urlInError = regexp.MustCompile(`https?://[^\s"'<>]+`)

// SanitizeError is what may be stored and rendered from a failed send. The URL is
// replaced wholesale, because "redact the token" keeps failing the moment a
// vendor moves its credential to another path segment.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	s := urlInError.ReplaceAllString(err.Error(), "<url redacted>")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	if len([]rune(s)) > 300 {
		s = string([]rune(s)[:300]) + "…"
	}
	return s
}

// ValidateChannel mirrors the file config's checks so the UI cannot store a
// channel the dispatcher would refuse to build. It never inspects a secret's
// value beyond presence.
func ValidateChannel(ch Channel) error {
	switch ch.Type {
	case "discord", "slack", "webhook":
		if !strings.HasPrefix(ch.Webhook, "https://") && !strings.HasPrefix(ch.Webhook, "http://") {
			return fmt.Errorf("webhook must be an http(s) URL")
		}
	case "telegram":
		if ch.BotToken == "" || ch.ChatID == "" {
			return fmt.Errorf("bot token and chat id are required")
		}
		if ch.APIBase != "" && !strings.HasPrefix(ch.APIBase, "https://") && !strings.HasPrefix(ch.APIBase, "http://") {
			return fmt.Errorf("api base must be an http(s) URL")
		}
	case "email":
		if ch.SMTPHost == "" || ch.From == "" || len(ch.To) == 0 {
			return fmt.Errorf("smtp host, from and at least one recipient are required")
		}
	default:
		return fmt.Errorf("unknown channel type %q", ch.Type)
	}
	if ch.HourlyCap < 0 || ch.DailyCeiling < 0 {
		return fmt.Errorf("caps must not be negative")
	}
	return nil
}

// senderFor builds one sender for one channel. Boot, reload and the test button
// share it, so a channel type the dispatcher knows can never be one the test
// button forgot.
func senderFor(ch Channel) (Sender, bool) {
	switch ch.Type {
	case "discord":
		return &Discord{Webhook: ch.Webhook}, true
	case "email":
		return &Email{Cfg: ch}, true
	case "slack":
		return &Slack{Webhook: ch.Webhook}, true
	case "telegram":
		return &Telegram{Token: ch.BotToken, ChatID: ch.ChatID, APIBase: ch.APIBase}, true
	case "webhook":
		return &Webhook{URL: ch.Webhook}, true
	}
	return nil, false
}

// TestChannel sends one message through the exact sender the dispatcher uses, so
// "Send test" cannot pass on a path production never takes.
func TestChannel(ctx context.Context, ch Channel) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sender, ok := senderFor(ch)
	if !ok {
		return fmt.Errorf("unknown channel type %q", ch.Type)
	}
	return sender.Send("nightpost test alert",
		"This is a test alert from nightpost. If you can read it, this channel works.")
}
