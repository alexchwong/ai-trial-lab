package engine

import (
	"errors"
	"slices"
	"strings"
)

const (
	BuildWorkerRole  = "rootless-build-worker"
	BuildWorkerState = "/home/user/.local/share/buildkit"
)

var workerCapabilities = []string{"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD", "NET_BIND_SERVICE", "NET_RAW", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT"}

func validWorkerArgs(args []string) bool {
	return len(args) == 1 && (args[0] == "--oci-worker-snapshotter=native" || args[0] == "--oci-worker-snapshotter=overlayfs")
}

func BuildWorkerImage(arch string) string {
	const repo = "docker.io/moby/buildkit@sha256:"
	switch arch {
	case "amd64":
		return repo + "6f24907d444607e49a0049e4a117c76b6daf928e528248c5e43fa2db74bc8624"
	case "arm64":
		return repo + "f121c8bb481ab98a8581d4279ec63e8451cd11ff9df7346dfce72604b718bb89"
	}
	return ""
}

func validateWorkerSpec(s *Spec) error {
	if s.Labels[LabelRole] != BuildWorkerRole || s.Labels[LabelOperation] == "" || s.Labels[LabelApp] == "" ||
		(s.Image != BuildWorkerImage("amd64") && s.Image != BuildWorkerImage("arm64")) ||
		s.User != "1000:1000" || s.Network != "atl_app_"+s.Labels[LabelApp] || !s.WritableRoot ||
		s.MemoryBytes <= 0 || s.CPUMillis <= 0 || s.PidsLimit <= 0 || !validWorkerArgs(s.Argv) ||
		len(s.ExtraNetworks)+len(s.Binds)+len(s.Devices)+len(s.Publish) != 0 ||
		len(s.Volumes) != 1 || s.Volumes[0].Target != BuildWorkerState || s.Volumes[0].ReadOnly {
		return errors.New("invalid rootless build worker profile")
	}
	return nil
}

func verifyWorkerShape(c Container) (bool, error) {
	appArmor := slices.Contains(c.SecurityOpt, "apparmor=unconfined") || slices.Contains(c.SecurityOpt, "apparmor:unconfined")
	options := []string{"seccomp=unconfined"}
	if appArmor {
		options = append(options, "apparmor=unconfined")
	}
	actual := make([]string, 0, len(c.SecurityOpt))
	for _, opt := range c.SecurityOpt {
		normalized := strings.Replace(opt, ":", "=", 1)
		// Docker consumes systempaths at create time on some versions.
		// The empty masked and read-only path sets below prove its effect.
		if normalized != "systempaths=unconfined" {
			actual = append(actual, normalized)
		}
	}
	capabilities := make([]string, 0, len(c.CapAdd))
	for _, capability := range c.CapAdd {
		capabilities = append(capabilities, strings.TrimPrefix(capability, "CAP_"))
	}
	if c.Labels[LabelOperation] == "" || (c.ImageRef != BuildWorkerImage("amd64") && c.ImageRef != BuildWorkerImage("arm64")) ||
		c.Privileged || c.ReadonlyRootfs || !sameSet(c.CapDrop, []string{"ALL"}) || !sameSet(capabilities, workerCapabilities) ||
		!sameSet(actual, options) || len(c.ReadonlyPaths)+len(c.MaskedPaths) != 0 ||
		c.PidMode == "host" || c.IpcMode == "host" || c.UsernsMode == "host" || c.User != "1000:1000" ||
		c.NetworkMode != "atl_app_"+c.Labels[LabelApp] || !sameSet(c.Networks, []string{c.NetworkMode}) ||
		len(c.Devices)+len(c.Ports) != 0 || !validWorkerArgs(c.Command) ||
		!slices.Equal(c.Entrypoint, []string{"rootlesskit", "buildkitd"}) ||
		len(c.Mounts) != 1 || c.Mounts[0].Type != "volume" || !c.Mounts[0].RW || c.Mounts[0].Destination != BuildWorkerState ||
		c.MemoryBytes <= 0 || c.NanoCPUs <= 0 || c.PidsLimit <= 0 || !c.HasBoundedLogs() {
		return false, errors.New("rootless worker profile drifted or could not be observed")
	}
	return appArmor, nil
}
