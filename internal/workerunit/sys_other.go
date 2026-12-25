//go:build !unix

package workerunit

import (
	"errors"
	"io/fs"
	"os"
)

// errNoFileRules refuses the root steps on a system without the file
// rules' calls. They run only on a unix bastion.
var errNoFileRules = errors.New("the enrollment's root steps need a unix system")

// StatOwner can't read an owner on this system.
func StatOwner(string, fs.FileInfo) (int, int, bool) { return 0, 0, false }

func unlinkNoFollow(string, string) error { return errNoFileRules }

func renameNoFollow(string, string, string, string) error { return errNoFileRules }

type dirState struct {
	made bool
}

func ensureDir(string, string, int, int, fs.FileMode, OwnerFunc) (dirState, error) {
	return dirState{}, errNoFileRules
}

func ownDir(string) error { return errNoFileRules }

func openTarget(string, string) (*os.File, error) { return nil, errNoFileRules }

func lockDir(string) (func(), error) { return nil, errNoFileRules }

func syncDir(string) error { return errNoFileRules }

func dirOwner(string, OwnerFunc) (int, int, error) { return 0, 0, errNoFileRules }
