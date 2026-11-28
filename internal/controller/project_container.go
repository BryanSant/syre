package controller

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A project opts into hermetic_container by naming an image or a Containerfile
// (SYR-4HJ5Q): its tasks and ticket chats then run in a container on a Linux machine
// with a container runtime, the host's agent and login mounted in. Projects that name
// neither are untouched.

// normalizeProjectContainer trims and checks a project's container settings: an image
// reference without spaces, or a Containerfile path inside the repo; not both.
func normalizeProjectContainer(image, file string) (string, string, error) {
	image, file = strings.TrimSpace(image), strings.TrimSpace(file)
	if image != "" && file != "" {
		return "", "", errors.New("set either container_image or containerfile, not both")
	}
	if len(image) > 255 || strings.ContainsAny(image, " \t\r\n") {
		return "", "", errors.New("container_image must be an image reference such as fedora:45 or ghcr.io/org/image:tag")
	}
	if file != "" {
		clean := path.Clean(strings.ReplaceAll(file, "\\", "/"))
		if len(file) > 255 || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return "", "", errors.New("containerfile must be a path inside the repo, such as Containerfile or .devcontainer/Dockerfile")
		}
		file = clean
	}
	return image, file, nil
}

// projectContainer is a project's container spec, or nil when it names none.
func projectContainer(p store.Project) *protocol.ContainerSpec {
	spec := &protocol.ContainerSpec{Image: p.ContainerImage, Containerfile: p.Containerfile}
	if spec.IsZero() {
		return nil
	}
	return spec
}

// projectContainerSpec looks up a project's container spec ("" or unknown: nil).
func (h *Hub) projectContainerSpec(ctx context.Context, projectID string) *protocol.ContainerSpec {
	if strings.TrimSpace(projectID) == "" {
		return nil
	}
	p, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return nil
	}
	return projectContainer(p)
}

// ticketContainerSpec is the container spec of a ticket's project.
func (h *Hub) ticketContainerSpec(ctx context.Context, ticketID string) *protocol.ContainerSpec {
	if strings.TrimSpace(ticketID) == "" {
		return nil
	}
	t, err := h.store.GetTicket(ctx, ticketID)
	if err != nil {
		return nil
	}
	return h.projectContainerSpec(ctx, t.ProjectID)
}
