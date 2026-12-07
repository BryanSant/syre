//go:build windows

package guest

// platformProvisioners: Podman and Docker (their Linux machines), whose containers have
// a network of their own, then WSL (an imported distribution, which shares the WSL
// network with every distribution: it restores it after, and runs one guest at a time).
func platformProvisioners(cfg ProvisionerConfig) []Provisioner {
	return []Provisioner{newContainerProvisioner(KindPodman), newContainerProvisioner(KindDocker), newWSLProvisioner(cfg.CacheDir)}
}
