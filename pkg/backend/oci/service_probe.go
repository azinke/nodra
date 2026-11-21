package oci

import (
	"net"
	"strconv"
	"strings"
	"time"
)

const serviceProbeArgument = "--nodra-internal-service-tcp-probe"

// HandleServiceProbe handles Nodra's re-executed TCP probe before CLI parsing.
// It never exits the process; the executable entrypoint owns the returned code.
func HandleServiceProbe(args []string) (handled bool, exitCode int) {
	if len(args) == 0 || args[0] != serviceProbeArgument {
		return false, 0
	}
	if len(args) != 6 {
		return true, 2
	}
	pid, err := strconv.Atoi(args[1])
	timeout, timeoutErr := time.ParseDuration(args[5])
	if err != nil || pid <= 0 || timeoutErr != nil || timeout <= 0 || timeout > serviceWaitTimeout || net.ParseIP(args[3]) == nil || len(args[2]) != 64 {
		return true, 2
	}
	for _, character := range args[2] {
		if !strings.ContainsRune("0123456789abcdef", character) {
			return true, 2
		}
	}
	var ports []int
	for _, value := range strings.Split(args[4], ",") {
		port, err := strconv.Atoi(value)
		if err != nil || port <= 0 || port > 65535 {
			return true, 2
		}
		ports = append(ports, port)
	}
	result := make(chan int, 1)
	go func() {
		result <- runServiceNamespaceProbe(pid, args[2], args[3], ports, timeout)
	}()
	return true, <-result
}
