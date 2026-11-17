//go:build !unix

package oci

// foreignOwned reports no foreign ownership where container bind mounts do
// not map container users to host file owners.
func foreignOwned(string) bool { return false }
