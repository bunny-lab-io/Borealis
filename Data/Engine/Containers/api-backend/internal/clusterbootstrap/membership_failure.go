package clusterbootstrap

// MembershipFailure is diagnostic only. The fixed client exits unsuccessfully
// for every entry. Never interpret a failed observation as membership evidence.
// Exit codes are part of the image/controller wire contract. Append new entries.
type MembershipFailure string

const firstMembershipFailureExit = 32

var membershipFailures = [...]MembershipFailure{
	"membership_request",
	"membership_host_identity",
	"membership_network_read",
	"membership_network_changed",
	"membership_listener",
	"membership_file_custody",
	"membership_client_certificate",
	"membership_version_read",
	"membership_version_changed",
	"membership_member_list_read",
	"membership_member_list_changed",
	"membership_node_read",
	"membership_node_changed",
	"membership_quorum_read",
	"membership_quorum_identity",
	"membership_quorum_changed",
	"membership_deadline",
	"membership_cleanup",
	"membership_manager_credentials",
	"membership_manager_transport",
	"membership_manager_response",
	"membership_receipt",
	"membership_receipt_write",
	"membership_quorum_deadline",
	"membership_canceled",
	"membership_csi_connect",
	"membership_csi_process",
	"membership_csi_listener",
	"membership_csi_path",
	"membership_csi_binding",
	"membership_csi_recheck",
	"membership_csi_process_changed",
	"membership_csi_listener_changed",
}

func (f MembershipFailure) Error() string { return string(f) }

func (f MembershipFailure) ExitCode() int {
	for i, known := range membershipFailures {
		if f == known {
			return firstMembershipFailureExit + i
		}
	}
	return 1
}

func MembershipFailureForExit(code int) MembershipFailure {
	if code < firstMembershipFailureExit || code >= firstMembershipFailureExit+len(membershipFailures) {
		return ""
	}
	return membershipFailures[code-firstMembershipFailureExit]
}
