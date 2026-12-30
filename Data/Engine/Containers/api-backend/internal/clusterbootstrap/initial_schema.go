package clusterbootstrap

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"strings"
	"sync"
)

// The same private artifact pins the installation consent, fixed SQL, and
// independent readback. No host or controller supplies SQL to the initializer.

//go:embed initial_schema.sql
var initialDDL string

//go:embed initial_catalog.sql
var initialCatalog string

var initialSchemaDigest = sync.OnceValue(func() string {
	if !PrivateInitialization {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(initialDDL+"\x00"+initialCatalog)))
})

func InitialSchemaDigest() string { return initialSchemaDigest() }

// InitialSchemaPlan is available exclusively for the matching private build.
func InitialSchemaPlan(digest string) (ddl, readback, fingerprint string) {
	if PrivateInitialization && digest == initialSchemaDigest() {
		_, rest, _ := strings.Cut(initialDDL, "\n-- catalog ")
		pin, _, _ := strings.Cut(rest, "\n")
		if initialDigestPattern.MatchString(pin) {
			return initialDDL, initialCatalog, pin
		}
	}
	return "", "", ""
}
