package clusterbootstrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
)

const JoiningPrerequisiteAsset = "Engine.sh"
const MaxJoiningPrerequisiteBytes = 2 << 20

// JoiningPrerequisiteScript retains immutable verified release bytes. The
// release reader supplies the asset size and digest from authenticated GitHub
// metadata for the original Engine's exact published release and source.
type JoiningPrerequisiteScript struct {
	content string
	digest  string
}

func ReadJoiningPrerequisiteScript(source io.Reader, expected Expected, size int64, assetDigest string) (*JoiningPrerequisiteScript, error) {
	digest, prefixed := strings.CutPrefix(assetDigest, "sha256:")
	if source == nil || expected.Validate() != nil || expected.Development != "" || size < 1 || size > MaxJoiningPrerequisiteBytes || !prefixed || !digestPattern.MatchString(digest) {
		return nil, errors.New("invalid joining prerequisite release asset")
	}
	content, err := io.ReadAll(io.LimitReader(source, size+1))
	hash := sha256.Sum256(content)
	if err != nil || int64(len(content)) != size || hex.EncodeToString(hash[:]) != digest {
		return nil, errors.New("joining prerequisite script differs from its published size or SHA-256")
	}
	// Earlier releases ran bootstrap setup for unknown arguments. Require the
	// verified release's explicit command dispatch before delivering it.
	if !bytes.Contains(content, []byte("\n    --joining-host-prerequisites)\n")) {
		return nil, errors.New("original Engine release lacks the joining prerequisite action")
	}
	return &JoiningPrerequisiteScript{content: string(content), digest: digest}, nil
}

func (s *JoiningPrerequisiteScript) Contents() (content, digest string, ok bool) {
	if s == nil || s.content == "" {
		return "", "", false
	}
	return s.content, s.digest, true
}
