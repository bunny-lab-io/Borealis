package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/curve25519"
)

// The bootstrap receipt records only the public identity, then the UID of the
// read-only projection. Neither a VIP nor a Secret name identifies this key.
type initialWireGuardBinding struct {
	Read              observedResource
	PublicDigest, UID string
}

const initialWireGuardName = "borealis-wireguard-server-keys"

func (b initialWireGuardBinding) pending() bool {
	return b.Read == observationAbsent && b.UID == "" && clusterBootstrapDigestPattern.MatchString(b.PublicDigest) &&
		b.PublicDigest != "sha256:"+strings.Repeat("0", 64)
}

func (b initialWireGuardBinding) bound() bool {
	return b.Read == observationPresent && clusterUUIDRE.MatchString(b.UID) && b.UID != "00000000-0000-0000-0000-000000000000" &&
		(initialWireGuardBinding{Read: observationAbsent, PublicDigest: b.PublicDigest}).pending()
}

// Require the actual matching keypair, including on a freshly mounted API or
// tunnel Pod. Never call ensureServerKeys to repair a missing projection.
func initialWireGuardDigest(k vpnClientKeys) string {
	private, err := base64.StdEncoding.Strict().DecodeString(k.Private)
	defer clear(private)
	if err != nil || len(private) != 32 || private[0]&7 != 0 || private[31]&192 != 64 ||
		base64.StdEncoding.EncodeToString(private) != k.Private {
		return ""
	}
	pub, err := curve25519.X25519(private, curve25519.Basepoint)
	if err != nil || subtle.ConstantTimeCompare([]byte(base64.StdEncoding.EncodeToString(pub)), []byte(k.Public)) != 1 {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(pub))
}

// Raw bytes match generateWireGuardKeyPair and the existing backup contract.
func (b initialWireGuardBinding) projected(private, public []byte) bool {
	return b.bound() && len(private) == 45 && len(public) == 45 && private[44] == '\n' && public[44] == '\n' &&
		initialWireGuardDigest(vpnClientKeys{Private: string(private[:44]), Public: string(public[:44])}) == b.PublicDigest
}

func observeInitialWireGuard(secret map[string]any, owner, digest string) (initialWireGuardBinding, bool) {
	m, ok := clusterSSHStorageMetadata(secret, "v1", "Secret", "borealis")
	metadata := clusterSSHStorageMap(secret, "metadata")
	data := clusterSSHStorageMap(secret, "data")
	if !ok || m.Name != initialWireGuardName || secret["type"] != "Opaque" || secret["immutable"] != true ||
		owner == "" || clusterSSHStorageMap(metadata, "annotations")[initialOwnerAnnotation] != owner ||
		!clusterSSHStorageEmptyList(metadata["ownerReferences"]) || len(data) != 2 {
		return initialWireGuardBinding{}, false
	}
	b := initialWireGuardBinding{observationPresent, digest, m.UID}
	private, err := base64.StdEncoding.Strict().DecodeString(clusterSSHStorageText(data, "server_private.key"))
	defer clear(private)
	public, pubErr := base64.StdEncoding.Strict().DecodeString(clusterSSHStorageText(data, "server_public.key"))
	if err != nil || pubErr != nil || !b.projected(private, public) {
		return initialWireGuardBinding{}, false
	}
	return b, true
}

const initialOwnerAnnotation = "engine.borealis.io/initial-owner"

// Verify the immutable Secret projection in the API process. Missing keys
// can never fall through to local generation, even on an address without VIP.
func (b initialWireGuardBinding) mounted() bool {
	if !b.bound() {
		return false
	}
	priv, err := wireGuardServerPrivateKeyPath()
	if err != nil {
		return false
	}
	pub, err := wireGuardServerPublicKeyPath()
	if err != nil {
		return false
	}
	p, err := os.ReadFile(priv)
	defer clear(p)
	if err != nil {
		return false
	}
	q, err := os.ReadFile(pub)
	return err == nil && b.projected(p, q)
}
