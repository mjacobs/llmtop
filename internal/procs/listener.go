package procs

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ListenerEndpoint returns the single TCP listener owned by the named binary.
// Use the collector's network tables: an inode from another network namespace
// must never turn into a request to the same port in this namespace.
func ListenerEndpoint(pid int32, name string) (string, bool) {
	dir := filepath.Join("/proc", strconv.FormatInt(int64(pid), 10))
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil || filepath.Base(strings.TrimSuffix(exe, " (deleted)")) != name {
		return "", false
	}
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return "", false
	}
	sockets := map[string]bool{}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
		if err == nil && strings.HasPrefix(target, "socket:[") {
			sockets[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
		}
	}
	if len(sockets) == 0 {
		return "", false
	}
	var endpoint string
	for _, table := range []string{"tcp", "tcp6"} {
		file, err := os.Open(filepath.Join("/proc/net", table))
		if err != nil {
			continue
		}
		scan := bufio.NewScanner(file)
		for scan.Scan() {
			f := strings.Fields(scan.Text())
			if len(f) < 10 || f[3] != "0A" || !sockets[f[9]] {
				continue
			}
			if ep, ok := tcpEndpoint(f[1]); ok {
				if endpoint != "" && endpoint != ep {
					_ = file.Close()
					return "", false
				}
				endpoint = ep
			}
		}
		err = scan.Err()
		_ = file.Close()
		if err != nil {
			return "", false
		}
	}
	return endpoint, endpoint != ""
}

// procfs prints IP addresses as native-endian 32-bit words in hex.
func tcpEndpoint(field string) (string, bool) {
	host, portText, ok := strings.Cut(field, ":")
	ip, err := hex.DecodeString(host)
	if !ok || err != nil || (len(ip) != net.IPv4len && len(ip) != net.IPv6len) {
		return "", false
	}
	for i := 0; i < len(ip); i += 4 {
		binary.NativeEndian.PutUint32(ip[i:], binary.BigEndian.Uint32(ip[i:]))
	}
	addr := net.IP(ip)
	if addr.IsUnspecified() {
		if addr.To4() != nil {
			addr = net.IPv4(127, 0, 0, 1)
		} else {
			addr = net.IPv6loopback
		}
	}
	port, err := strconv.ParseUint(portText, 16, 16)
	if err != nil || port == 0 {
		return "", false
	}
	return "http://" + net.JoinHostPort(addr.String(), strconv.Itoa(int(port))), true
}
