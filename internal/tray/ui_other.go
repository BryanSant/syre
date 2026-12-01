//go:build !darwin && !linux && !windows

package tray

import (
	"context"
	"errors"
)

type noUI struct{}

func newUI() UI { return noUI{} }

func (noUI) Run(context.Context, *Provider) error { return errors.New("no system tray on this OS") }
