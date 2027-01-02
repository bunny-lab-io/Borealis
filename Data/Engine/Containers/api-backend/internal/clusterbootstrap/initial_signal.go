package clusterbootstrap

// Pinned #543 policy identities shared by installed and API-side preflight.
func InitialSignalVerified(ubuntu, profile string) bool {
	switch ubuntu {
	case "24.04":
		return profile == "ubuntu-24.04"
	case "26.04":
		return profile == "c630a70d68d83a36637fa6f307cd064d458086d9a9dc13f5eadf433f73dcafbf" ||
			profile == "13d7355b453c80356176c451d0654fa75b6f2dba2e653af339f1f9a42362acbf"
	default:
		return false
	}
}
