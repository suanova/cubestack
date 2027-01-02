// Sample virtual machines shown by the virtualization preview page and the
// overview workload panel. This page is a local design preview (no cluster
// VirtualMachine CRs are read yet), so the seed data lives here so both views
// show the same rows.

export type VmStatus = "Running" | "Stopped" | "Starting" | "Error";

export interface VmSeed {
  name: string;
  namespace: string;
  os: string;
  status: VmStatus;
  cpu: number;
  memory: number;
  disk: number;
  node: string;
  ip: string;
  age: string;
}

export const initialVMs: VmSeed[] = [
  { name: "win11-workstation", namespace: "engineering", os: "Windows 11", status: "Running", cpu: 8, memory: 16, disk: 120, node: "worker-gpu-01", ip: "10.42.1.18", age: "12d" },
  { name: "ubuntu-build-01", namespace: "engineering", os: "Ubuntu 24.04", status: "Running", cpu: 4, memory: 8, disk: 80, node: "worker-02", ip: "10.42.2.31", age: "5d" },
  { name: "centos-migration", namespace: "data-platform", os: "CentOS Stream 9", status: "Stopped", cpu: 4, memory: 16, disk: 200, node: "—", ip: "—", age: "21d" },
  { name: "rocky-db-lab", namespace: "data-platform", os: "Rocky Linux 9", status: "Running", cpu: 8, memory: 32, disk: 500, node: "worker-03", ip: "10.42.3.07", age: "2d" },
  { name: "fedora-test-01", namespace: "sandbox", os: "Fedora 41", status: "Starting", cpu: 2, memory: 4, disk: 40, node: "worker-02", ip: "—", age: "4m" },
];
