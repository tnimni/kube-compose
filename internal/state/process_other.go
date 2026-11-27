//go:build !unix

package state

// processAlive conservatively assumes the holder is alive; the lease TTL
// still bounds how long a crashed holder blocks others.
func processAlive(pid int) bool { return pid > 0 }
