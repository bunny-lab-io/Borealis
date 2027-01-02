package clusterbootstrap

import (
	"encoding/json"
	"time"
)

// This command is meaningful only within the already-authenticated node
// manager action channel. A ticket names an effect, never a host command,
// manifest, grant, capability, journal file, or executable path.
const InitialWorkloadVerb = "CreateInitialWorkload"

type InitialDelivery struct {
	Workload             InitialWorkload
	ControllerPod, Nonce string
	System               uint64
	Epoch                int64
	Expires              int64
}

func (d InitialDelivery) Valid(now time.Time) bool {
	r := d.Workload
	return r.Validate() == nil && sessionHostname.MatchString(r.Holder) && d.System != 0 && d.Epoch == 1 &&
		nonzeroPreparationUUID(d.ControllerPod) && nonzeroPreparationUUID(d.Nonce) && d.ControllerPod != d.Nonce && d.ControllerPod != r.ControllerUID &&
		now.Before(time.UnixMilli(d.Expires)) && !time.UnixMilli(d.Expires).After(now.Add(25*time.Second))
}
func DecodeInitialDelivery(raw string, now time.Time) (InitialDelivery, error) {
	var d InitialDelivery
	if len(raw) > 2048 || json.Unmarshal([]byte(raw), &d) != nil || !d.Valid(now) {
		return InitialDelivery{}, ErrSessionAuthority
	}
	canonical, err := json.Marshal(d)
	if err != nil || raw != string(canonical) {
		return InitialDelivery{}, ErrSessionAuthority
	}
	return d, nil
}
