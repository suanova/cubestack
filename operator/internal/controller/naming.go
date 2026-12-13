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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// derivedNameLimit is the length a shortened derivation is held to. The
// derivation is one name with a suffix appended to it — dotless for every
// caller here — and a DNS-1123 label is at most this long, so a pair that does
// not fit is packed into a label of at most this length.
const derivedNameLimit = 63

// derivedName is the name of an object the platform creates for a resource,
// from the resource's own name and the suffix that says which object it is.
// The resource name comes first, so a derived object sorts next to its owner
// and a reader can tell whose it is.
//
// The pair does not always fit. A name is a DNS-1123 subdomain: at most 253
// characters in all, and at most 63 in each of its dot-separated labels. The
// API server checks only the first of those, so a dotless name of 100
// characters is stored happily and then has no label to be resolved in — which
// matters here because some of these names are served: the derived SSH Service
// and the Route are hostnames a client looks up. The names users write are held
// to 63 for the same reason (VMEnvironment, design §A.1). So the pair is used
// exactly as written when it is a name DNS can carry — which is every object
// created before this rule — and otherwise the resource name is cut to make
// room, the whole of it is hashed into the digest, and the suffix kept, so the
// result is legal and two long names cannot collapse onto one object.
//
// Two derived names keep their own bodies: ::ipam.DefaultNADName is another
// package's rule for another name space, and vmSSHServiceName folds the dots a
// Service label may not carry before hashing, which changes what the digest
// covers.
//
// A pair that shortens is a rename, and nothing is migrated from the old name:
// every lookup asks for the derived name, so an object the previous naming made
// under the long one is not found again. For a key or token Secret that is an
// identity the user already holds — a pinned host key, a downloaded private
// key, a saved token — and for a disk it is the claim the guest's data is in.
//
// How long a resource name has to be to reach the shortening is the suffix's
// business, and the suffixes differ: 49 characters for a DevEnvironment's
// longest ("-ssh-client-key"), 26 for a data disk whose own name is at its
// 32-character cap ("-data-" and the disk). Below that every pair fits and is
// unchanged, and from there up only the pairs that were never a DNS name are
// the ones this rule alters.
func derivedName(name, suffix string) string {
	candidate := name + suffix
	if isResolvableName(candidate) {
		return candidate
	}

	sum := sha256.Sum256([]byte(name))
	digest := hex.EncodeToString(sum[:4])
	keep := derivedNameLimit - len(suffix) - 1 - len(digest)
	switch {
	case keep > len(name):
		keep = len(name)
	case keep < 0:
		keep = 0
	}
	// A cut can leave the prefix ending in '-' or '.', neither of which is a
	// legal place for a label boundary once the digest follows.
	prefix := strings.TrimRight(name[:keep], "-.")
	if prefix == "" {
		// A suffix long enough to leave no room for any of the name: the digest
		// carries the whole of it, and the result must not start with '-'.
		return digest + suffix
	}
	return prefix + "-" + digest + suffix
}

// isResolvableName reports whether a name is one DNS can carry: a DNS-1123
// subdomain — at most 253 characters — whose every dot-separated label is a
// DNS-1123 label. The API server enforces the length of the whole only, so a
// single label longer than 63 characters passes it and no resolver will hold it.
func isResolvableName(name string) bool {
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}
