//go:build windows

package guest

// platformProvisioners: WSL (an imported distribution), then Podman and Docker (their
// Linux machines).
func platformProvisioners(cfg ProvisionerConfig) []Provisioner {
	return []Provisioner{newWSLProvisioner(cfg.CacheDir), newContainerProvisioner(KindPodman), newContainerProvisioner(KindDocker)}
}
