package kha

import (
	"bytes"
	"encoding/base64"
	json "encoding/json/v2"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestVerifyProjectWebhookSignature(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := bytes.Repeat([]byte{0x83}, 32)
		secret := "whsec_" + base64.StdEncoding.EncodeToString(key)
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		body := []byte(`{"type":"event","id":"whev_project","created_at":"2026-11-05T00:00:00Z","data":{"type":"agent.updated","id":"agent_1","project_id":"project_1"}}`)
		signature := webhookSign(string(key), "whev_project", timestamp, body)
		if err := VerifyProjectWebhookSignature(secret, "whev_project", timestamp, signature, body); err != nil {
			t.Fatal(err)
		}
		var event WebhookEvent
		if err := json.Unmarshal(body, &event); err != nil {
			t.Fatal(err)
		}
		if data := event.Data.AsAgentUpdatedEventData(); event.ID != "whev_project" || data == nil || data.ID != "agent_1" || data.ProjectID != "project_1" {
			t.Fatalf("incorrect parsed event: %+v", event)
		}
		for _, tc := range []struct{ name, secret string }{
			{"empty", ""}, {"missing prefix", string(key)}, {"invalid base64", "whsec_!"},
			{"missing padding", "whsec_" + base64.RawStdEncoding.EncodeToString(key)},
			{"short key", "whsec_" + base64.StdEncoding.EncodeToString(key[:24])},
			{"newline", secret + "\n"},
		} {
			if err := VerifyProjectWebhookSignature(tc.secret, "whev_project", timestamp, signature, body); err == nil {
				t.Errorf("accepted invalid project secret: %s", tc.name)
			}
		}
		if err := VerifyProjectWebhookSignature(secret, "whev_other", timestamp, signature, body); err == nil {
			t.Fatal("accepted a different event identity")
		}
		if err := VerifyProjectWebhookSignature(secret, "whev_project", timestamp, signature, append(bytes.Clone(body), ' ')); err == nil {
			t.Fatal("accepted changed body bytes")
		}
		if err := VerifyWebhookSignature(secret, "whev_project", timestamp, signature, body); err == nil {
			t.Fatal("Trigger verification unexpectedly decoded a project secret")
		}
	})
}
