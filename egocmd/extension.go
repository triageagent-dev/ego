package egocmd

import "github.com/triageagent-dev/ego/internal/api"

// What a program that embeds ego sees of the server's extension point (internal/api/extension.go).
type (
	Extension   = api.Extension
	Panel       = api.Panel
	Host        = api.Host
	Access      = api.Access
	Role        = api.Role
	RoleBinding = api.RoleBinding
	RoleStore   = api.RoleStore
)

// The roles a binding takes.
const (
	RoleAdmin  = api.RoleAdmin
	RoleMember = api.RoleMember
	RoleViewer = api.RoleViewer
	RoleNone   = api.RoleNone
)

// Version is ego's own version, for a host that reports both.
var Version = api.Version
