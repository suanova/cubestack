package renderer

import aiv1alpha1 "github.com/suanova/cubestack/api/v1alpha1"

// RoleRuntime is the runtime a role resolved to through the platform GPU
// catalog: the GPU vendor and concrete product type the role schedules on, and
// the effective container image of the role. Vendor and GPUType are empty for
// a CPU-only role.
type RoleRuntime struct {
	Vendor  aiv1alpha1.AcceleratorVendor // empty for CPU-only roles
	GPUType string                       // empty for CPU-only roles
	Image   string                       // effective image of the role
}
