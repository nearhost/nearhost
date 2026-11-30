package cli

import (
	"context"

	"github.com/nearhost/nearhost/internal/control"
)

// The setup routes, which the core cannot do yet: each answers
// control.ErrUnimplemented, so its route answers 501. Later work replaces
// these one by one.

func (o *coreOps) SSHHosts(context.Context) ([]control.SSHHost, error) {
	return nil, control.ErrUnimplemented
}

func (o *coreOps) ServerSetup(string) (control.ServerSetup, error) {
	return control.ServerSetup{}, control.ErrUnimplemented
}

func (o *coreOps) HostKey(context.Context, string) (control.HostKey, error) {
	return control.HostKey{}, control.ErrUnimplemented
}

func (o *coreOps) TrustHostKey(context.Context, string, string) error {
	return control.ErrUnimplemented
}

func (o *coreOps) CheckServer(context.Context, string) error { return control.ErrUnimplemented }

func (o *coreOps) SSHKey(context.Context, string) (control.SSHKey, error) {
	return control.SSHKey{}, control.ErrUnimplemented
}

func (o *coreOps) CreateSSHKey(context.Context) (control.SSHKey, error) {
	return control.SSHKey{}, control.ErrUnimplemented
}

func (o *coreOps) InstallKey(context.Context, string, string, []byte) error {
	return control.ErrUnimplemented
}

func (o *coreOps) AddServer(control.ServerBody) (control.ServerSetup, error) {
	return control.ServerSetup{}, control.ErrUnimplemented
}

func (o *coreOps) EditServer(string, control.ServerBody) (control.ServerSetup, error) {
	return control.ServerSetup{}, control.ErrUnimplemented
}

func (o *coreOps) RemoveServer(string) error { return control.ErrUnimplemented }

func (o *coreOps) Folders(context.Context, string, string) (control.Folders, error) {
	return control.Folders{}, control.ErrUnimplemented
}

func (o *coreOps) Detect(context.Context, control.DetectBody) (control.Draft, error) {
	return control.Draft{}, control.ErrUnimplemented
}

func (o *coreOps) CheckNames(control.NamesBody) (control.NamesResult, error) {
	return control.NamesResult{}, control.ErrUnimplemented
}

func (o *coreOps) AnswerRegistry(context.Context, string) (string, error) {
	return "", control.ErrUnimplemented
}

func (o *coreOps) EnablePresets(context.Context, []string) ([]string, error) {
	return nil, control.ErrUnimplemented
}

func (o *coreOps) ProjectSetup(string) (control.ProjectSetup, error) {
	return control.ProjectSetup{}, control.ErrUnimplemented
}

func (o *coreOps) AddProject(context.Context, control.ProjectBody) (control.ProjectSetup, error) {
	return control.ProjectSetup{}, control.ErrUnimplemented
}

func (o *coreOps) EditProject(context.Context, string, control.ProjectBody) (control.ProjectSetup, error) {
	return control.ProjectSetup{}, control.ErrUnimplemented
}

func (o *coreOps) RemoveProject(string) error { return control.ErrUnimplemented }
