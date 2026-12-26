package clusterremote

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
)

type PairSystem struct {
	DiskBytes     uint64
	GitExecutable bool
}

// Check the source verifier prerequisite, root disk and K3s endpoint. The
// existing pinned SSH connection and privileged runner supply target custody.
func (client *Client) InspectPairSystem(ctx context.Context, sudo []byte, vip string) (PairSystem, error) {
	ip, err := netip.ParseAddr(vip)
	if err != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != vip {
		return PairSystem{}, ErrPreparationProposal
	}
	const program = `import os,pathlib,socket,sys
device=os.stat("/").st_dev
root=pathlib.Path("/sys/dev/block/%d:%d"%(os.major(device),os.minor(device))).resolve(strict=True)
def disks(node, depth):
    if depth>12: raise ValueError()
    if (node/"partition").exists(): return disks(node.parent,depth+1)
    slaves=list((node/"slaves").iterdir())
    if slaves: return set.union(*(disks(n.resolve(strict=True),depth+1) for n in slaves))
    if "/virtual/" in str(node): raise ValueError()
    return {node}
physical=disks(root,0)
if len(physical)!=1: raise ValueError()
size=int((physical.pop()/"size").read_text())*512
with socket.create_connection((sys.argv[1],6443),timeout=4): pass
git = "/usr/bin/git"
print(size, "present" if os.path.isfile(git) and os.access(git, os.X_OK) else "missing")`
	command := buildPrivilegedInspectionCommand("/usr/sbin:/usr/bin:/sbin:/bin", "exec /usr/bin/python3 -I -B -c "+shellConstant(program)+" "+shellConstant(vip)+" 2>/dev/null")
	out, err := client.inspectPrivilegedOutput(ctx, sudo, command)
	if err != nil {
		return PairSystem{}, err
	}
	return parsePairSystem(out)
}

func parsePairSystem(out []byte) (PairSystem, error) {
	fields := strings.Fields(string(out))
	if len(fields) != 2 || (fields[1] != "present" && fields[1] != "missing") {
		return PairSystem{}, ErrPreparationProposal
	}
	size, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || size == 0 {
		return PairSystem{}, ErrPreparationProposal
	}
	return PairSystem{DiskBytes: size, GitExecutable: fields[1] == "present"}, nil
}
