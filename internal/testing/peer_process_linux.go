//go:build linux

package testing

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// peerProcessSupported: Linux tells which process holds a TCP socket
// through /proc.
const peerProcessSupported = true

// socketInode returns the inode of the TCP socket whose local end is addr
// (host:port, as an HTTP server sees its peer in RemoteAddr), read from
// /proc/net/tcp and /proc/net/tcp6; false when no socket has that end.
func socketInode(addr string) (string, bool) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false
	}
	ip := net.ParseIP(host)
	port, err := strconv.ParseUint(portText, 10, 16)
	if ip == nil || err != nil {
		return "", false
	}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		if inode, ok := findSocketInode(table, ip, uint16(port)); ok {
			return inode, true
		}
	}
	return "", false
}

// findSocketInode scans one /proc/net/tcp* table for the socket whose local
// address is ip:port.
func findSocketInode(table string, ip net.IP, port uint16) (string, bool) {
	f, err := os.Open(table) //nolint:gosec // a fixed /proc path
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Scan() // the header
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 {
			continue
		}
		localIP, localPort, ok := parseProcNetAddr(fields[1])
		if !ok || localPort != port || !localIP.Equal(ip) {
			continue
		}
		if inode := fields[9]; inode != "0" {
			return inode, true
		}
	}
	return "", false
}

// parseProcNetAddr parses a /proc/net/tcp* address, "0100007F:1F90": the IP
// as 32-bit words in host (little-endian) byte order, the port in hex.
func parseProcNetAddr(s string) (net.IP, uint16, bool) {
	hexIP, hexPort, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, false
	}
	raw, err := hex.DecodeString(hexIP)
	if err != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return nil, 0, false
	}
	ip := make(net.IP, len(raw))
	for word := 0; word < len(raw); word += 4 {
		for i := 0; i < 4; i++ {
			ip[word+i] = raw[word+3-i]
		}
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return nil, 0, false
	}
	return ip, uint16(port), true
}

// processHoldsSocket reports whether process pid has the socket with inode
// open.
func processHoldsSocket(pid int, inode string) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	want := fmt.Sprintf("socket:[%s]", inode)
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil && target == want {
			return true
		}
	}
	return false
}
