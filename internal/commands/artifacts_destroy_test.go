package commands

import (
	"strings"
	"testing"
)

// destroy deletes the data disk with the VM, so the help and the refusal
// without --yes both say what goes with it.
func TestArtifactsDestroySaysWhatItDeletes(t *testing.T) {
	for where, text := range map[string]string{
		"help":    NewArtifactsCmd().Long,
		"refusal": errArtifactsDestroyUnconfirmed.Error(),
	} {
		words := strings.Join(strings.Fields(text), " ")
		for _, want := range []string{"releases", "stemcells", "blobstore", "data disk", "for good"} {
			if !strings.Contains(words, want) {
				t.Errorf("the %s doesn't say %q: %s", where, want, words)
			}
		}
	}
}
