package config

import (
	"net"
	"strconv"
)

const maxPort = 65535

// ValidHostPort reports whether s is "host:port" with a non-empty host and a
// numeric port in 1-65535.
func ValidHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= maxPort
}
