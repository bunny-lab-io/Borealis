package agentruntime

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/bunny-lab-io/borealis/go-agent/internal/auth"
)

func TestRecoveryReachability(t *testing.T) {
	id, err := auth.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	const guid = "DA80B1E2-24BF-4954-919A-7944410C0992"
	challenge := strings.Repeat("af", 32)
	packet := map[string]any{"device_guid": guid, "challenge": challenge}
	reply, err := answerRecoveryReachability(id, strings.ToLower(guid), "system", packet)
	if err != nil {
		t.Fatal(err)
	}
	fields := reply.(map[string]any)
	sig, err := base64.StdEncoding.DecodeString(fields["signature"].(string))
	raw, _ := hex.DecodeString(challenge)
	if err != nil || len(fields) != 2 || fields["public_key"] != id.PublicB64() ||
		!ed25519.Verify(id.PublicKey, append([]byte("borealis/recovery/agent-reachability/v1\x00"), raw...), sig) ||
		ed25519.Verify(id.PublicKey, raw, sig) {
		t.Fatal("invalid challenge response")
	}
	for _, tc := range []struct {
		mode string
		data any
	}{
		{"currentuser", packet}, {"system", nil}, {"system", map[string]any{"device_guid": "foreign", "challenge": challenge}},
		{"system", map[string]any{"device_guid": guid, "challenge": strings.ToUpper(challenge)}},
		{"system", map[string]any{"device_guid": guid, "challenge": challenge[:62]}},
		{"system", map[string]any{"device_guid": guid, "challenge": challenge, "action": "anything"}},
	} {
		if got, err := answerRecoveryReachability(id, guid, tc.mode, tc.data); err == nil || got != nil {
			t.Fatal("invalid challenge accepted")
		}
	}
}
