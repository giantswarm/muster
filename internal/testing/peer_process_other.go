//go:build !linux

package testing

// peerProcessSupported: only Linux tells which process holds a TCP socket
// (through /proc); elsewhere calls[].replica stays empty.
const peerProcessSupported = false

func socketInode(string) (string, bool) { return "", false }

func processHoldsSocket(int, string) bool { return false }
