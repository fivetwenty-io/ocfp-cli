package commands

import "github.com/fivetwenty-io/ocfp-cli/internal/pve/foundation"

// cpiRoleID is the Proxmox role the CPI account is bound to.
const cpiRoleID = "OCFPCpi"

// cpiRunbook is the runbook that creates the role and owns its privilege
// list. Errors point operators at it because ocfp does not create the role.
const cpiRunbook = "docs/runbooks/pve/02-pve-foundation.md"

// cpiRolePrivileges is the privilege set the OCFPCpi role must hold. A test
// fails when it and the runbook's `pmx pve access role create` block differ.
var cpiRolePrivileges = foundation.RolePrivileges() //nolint:gochecknoglobals // constant list
