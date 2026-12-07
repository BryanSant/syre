//go:build !windows

package guest

// platformProvisioners: Podman, then Docker (Linux; macOS through their machines).
func platformProvisioners(ProvisionerConfig) []Provisioner {
	return []Provisioner{newContainerProvisioner(KindPodman), newContainerProvisioner(KindDocker)}
}
