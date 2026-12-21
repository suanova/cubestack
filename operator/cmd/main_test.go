/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import "testing"

func TestValidateRDMAResource(t *testing.T) {
	cases := []struct {
		value string
		ok    bool
	}{
		{"rdma/ib_shared_devices", true},
		{"rdma/roce_shared_devices", true},
		{"example.com/rdma", true},
		{"", false},
		{"rdma/", false},
		{"/hca", false},
		{"rdma/hca/extra", false},
		{"rdma/hca shared", false},
		// Unqualified: a label key and a qualified name, but not an extended
		// resource — pod admission rejects it, so the environment never starts.
		{"example", false},
		// Unqualified and native: accepted everywhere, and understood as a
		// request for storage rather than for a device.
		{"ephemeral-storage", false},
		{"hugepages-2Mi", false},
		{"cpu", false},
		{"memory", false},
		{"nvidia.com/gpu", false},
		{"metax-tech.com/gpu", false},
		{"alibabacloud.com/ppu", false},
		{"amd.com/gpu", false},
		{"requests.rdma/hca", false},
	}
	for _, c := range cases {
		err := validateRDMAResource("rdma-ib-resource", c.value)
		if c.ok && err != nil {
			t.Errorf("validateRDMAResource(%q) = %v, want nil", c.value, err)
		}
		if !c.ok && err == nil {
			t.Errorf("validateRDMAResource(%q) = nil, want an error", c.value)
		}
	}
}

func TestValidateVMClusterCIDR(t *testing.T) {
	cases := []struct {
		value string
		ok    bool
	}{
		{"10.233.0.0/18", true},
		{"10.233.64.0/18", true},
		{"10.0.0.0/8", true},
		{"0.0.0.0/0", true},
		{"10.233.0.0", false},
		{"10.233.0.0/33", false},
		{"10.233.0.0/-1", false},
		{"", false},
		{"not a cidr", false},
		// An IPv6 prefix parses, so only the family check catches it — and the
		// pod network's routes are laid via an IPv4 gateway.
		{"fd00::/8", false},
		{"2001:db8::/32", false},
	}
	for _, c := range cases {
		err := validateVMClusterCIDR(c.value)
		if c.ok && err != nil {
			t.Errorf("validateVMClusterCIDR(%q) = %v, want nil", c.value, err)
		}
		if !c.ok && err == nil {
			t.Errorf("validateVMClusterCIDR(%q) = nil, want an error", c.value)
		}
	}
}
