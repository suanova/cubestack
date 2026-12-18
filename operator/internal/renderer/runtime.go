package renderer

// RoleRuntime is the runtime a role resolved to through the platform GPU
// catalog: the device contract the role schedules on — the extended resource
// name its pod requests and the node label key that carries the GPU model —
// the concrete product type, and the effective container image of the role.
// All GPU fields are empty for a CPU-only role.
type RoleRuntime struct {
	Resource     string // GPU extended resource name; empty for CPU-only roles
	ProductLabel string // node label key carrying the GPU model; empty for CPU-only roles
	GPUType      string // empty for CPU-only roles
	Image        string // effective image of the role
}
