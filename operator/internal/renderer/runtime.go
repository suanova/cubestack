package renderer

// RoleRuntime is the runtime a role resolved to through the platform GPU
// catalog: the device contract the role schedules on — the extended resource
// name its pod requests and the node label key that carries the GPU model —
// the concrete product type, the effective container image of the role, and
// the engine build line its build belongs to. All GPU fields and Line are
// empty for a CPU-only role.
type RoleRuntime struct {
	Resource     string // GPU extended resource name; empty for CPU-only roles
	ProductLabel string // node label key carrying the GPU model; empty for CPU-only roles
	GPUType      string // empty for CPU-only roles
	Image        string // effective image of the role
	Line         string // engine build line, empty when no build resolved
}
