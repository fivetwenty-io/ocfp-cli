package pve

import "testing"

// A teardown must never delete a template, so a read of one has to say so.
func TestVMToInstanceMarksATemplate(t *testing.T) {
	t.Parallel()

	manager := &ComputeManager{}

	for template, want := range map[float64]bool{1: true, 0: false} {
		got := manager.vmToInstance(9000, "node-a", map[string]interface{}{}, map[string]interface{}{"template": template})
		if got.Template != want {
			t.Errorf("template %v: Template = %v, want %v", template, got.Template, want)
		}
	}
}
