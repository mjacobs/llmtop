package procs

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ListenerEndpoint returns the single TCP listener owned by a configured executable.
// Use the collector's network tables: an inode from another network namespace
// must never turn into a request to the same port in this namespace.
func ListenerEndpoint(info ProcInfo, names []string) (string, bool) {
	if len(names) == 0 || len(info.Cmdline) == 0 {
		return "", false
	}
	dir := filepath.Join("/proc", strconv.FormatInt(int64(info.PID), 10))
	if !matchesExecutable(dir, info.Cmdline[0], names) {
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
	return listenerForSockets("/proc/net", sockets)
}

func listenerForSockets(netDir string, sockets map[string]bool) (string, bool) {
	var endpoint string
	for _, table := range []string{"tcp", "tcp6"} {
		file, err := os.Open(filepath.Join(netDir, table))
		if err != nil {
			continue
		}
		scan := bufio.NewScanner(file)
		for scan.Scan() {
			f := strings.Fields(scan.Text())
			if len(f) < 10 || f[3] != "0A" || !sockets[f[9]] {
				continue
			}
			ep, ok := tcpEndpoint(f[1], netDir)
			if !ok || (endpoint != "" && endpoint != ep) {
				_ = file.Close()
				return "", false
			}
			endpoint = ep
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
func tcpEndpoint(field, netDir string) (string, bool) {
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
	hostname := addr.String()
	if addr.To4() == nil && addr.IsLinkLocalUnicast() {
		zone := linkLocalZone(addr, netDir)
		if zone == "" {
			return "", false
		}
		hostname += "%" + zone
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(hostname, strconv.Itoa(int(port)))}
	return u.String(), true
}

// tcp6 omits the scope ID. if_inet6 lists the address (in network byte order)
// and its interface in the same namespace. Multiple matches cannot identify
// which interface owns this listener.
func linkLocalZone(ip net.IP, netDir string) string {
	data, err := os.ReadFile(filepath.Join(netDir, "if_inet6"))
	if err != nil {
		return ""
	}
	addr := hex.EncodeToString(ip)
	var zone string
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 6 && f[0] == addr {
			if zone != "" && zone != f[5] {
				return ""
			}
			zone = f[5]
		}
	}
	return zone
}

func matchesExecutable(dir, argv0 string, names []string) bool {
	exe := filepath.Join(dir, "exe")
	target, err := os.Readlink(exe)
	if err != nil {
		return false
	}
	if slices.Contains(names, filepath.Base(strings.TrimSuffix(target, " (deleted)"))) {
		return true
	}
	// argv[0] is only a candidate alias. Verify that the named file is the
	// running executable before treating its basename as a match.
	if !slices.Contains(names, filepath.Base(argv0)) {
		return false
	}
	running, err := os.Stat(exe)
	if err != nil {
		return false
	}
	if strings.ContainsRune(argv0, filepath.Separator) {
		alias, err := os.Stat(processPath(dir, argv0))
		return err == nil && os.SameFile(running, alias)
	}
	// The shell passed a bare name. Search using the target's initial PATH
	// and filesystem view. A PATH entry supplies a candidate, not identity.
	path, ok := processSearchPath(dir)
	if !ok {
		return false
	}
	for entry := range strings.SplitSeq(path, ":") {
		if entry == "" {
			entry = "." // an empty PATH component denotes the working directory
		}
		alias, err := os.Stat(processPath(dir, entry+"/"+argv0))
		if err == nil && alias.Mode().IsRegular() && alias.Mode().Perm()&0111 != 0 {
			return os.SameFile(running, alias)
		}
	}
	return false
}

func processPath(dir, name string) string {
	base := "cwd"
	if filepath.IsAbs(name) {
		base = "root"
	}
	// Keep the original path components: resolving a symlink followed
	// by ".." is different from cleaning the path before the stat.
	return filepath.Join(dir, base) + string(filepath.Separator) + name
}

// processSearchPath extracts only PATH from the NUL-separated exec environment.
// Discard other entries in fixed-size fragments. Missing or unreadable evidence
// leaves a bare alias unresolved.
func processSearchPath(dir string) (string, bool) {
	f, err := os.Open(filepath.Join(dir, "environ"))
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	// Bound reads even if the process has relocated its environment since exec.
	r := bufio.NewReader(io.LimitReader(f, 8<<20))
	const prefix = "PATH="
	for {
		head, _ := r.Peek(len(prefix))
		if string(head) == prefix {
			_, _ = r.Discard(len(prefix))
			value, err := r.ReadString(0)
			return strings.TrimSuffix(value, "\x00"), err == nil
		}
		_, err := r.ReadSlice(0)
		for err == bufio.ErrBufferFull {
			_, err = r.ReadSlice(0)
		}
		if err != nil {
			return "", false
		}
	}
}
