package agentruntime

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/bunny-lab-io/borealis/go-agent/internal/auth"
)

// Only the enrolled SYSTEM Agent answers. Sign a fixed-domain digest; never
// interpret the challenge as an operation or return any local inventory.
func answerRecoveryReachability(identity auth.Identity, guid, mode string, packet any) (any, error) {
	msg, ok := packet.(map[string]any)
	target, _ := msg["device_guid"].(string)
	challenge, _ := msg["challenge"].(string)
	if !ok || len(msg) != 2 || mode != "system" || guid == "" || target != strings.ToUpper(guid) ||
		len(challenge) != 64 || len(identity.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid recovery reachability challenge")
	}
	digest, err := hex.DecodeString(challenge)
	if err != nil || hex.EncodeToString(digest) != challenge {
		return nil, errors.New("invalid recovery reachability challenge")
	}
	signature := identity.Sign(append([]byte("borealis/recovery/agent-reachability/v1\x00"), digest...))
	return map[string]any{"public_key": identity.PublicB64(), "signature": base64.StdEncoding.EncodeToString(signature)}, nil
}

func (a *Agent) recoveryReachability(_ context.Context, packet any) (any, error) {
	return answerRecoveryReachability(a.authClient.Identity(), a.authClient.GUID(), auth.NormalizeServiceMode(a.options.ServiceMode), packet)
}
