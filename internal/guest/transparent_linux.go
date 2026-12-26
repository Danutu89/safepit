package guest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// How connections reach the agent, in a guest that has no NIC and may have no
// iptables:
//
//   - Routing rules after all the others send TCP, and UDP to port 53, that no
//     other route takes to a table where every address is local. Docker's
//     bridges keep their routes, and anything else (ping, QUIC) still fails at
//     once. Containers' packets come this way too.
//   - An sk_lookup BPF program gives what then arrives for an address outside
//     the sandbox to the agent's sockets, whatever its port. Programs and
//     containers that listen in the sandbox are not affected: loopback and
//     private addresses are left alone.
const (
	transparentTable = 3128
	transparentPrio  = 40000 // after the main (32766) and default tables
)

// TransparentEgress is the running listener, DNS server and BPF program. The
// routes stay: without the program connections are refused.
type TransparentEgress struct {
	fwd  *EgressForwarder
	dns  *net.UDPConn
	link int
	done chan struct{}
}

// StartTransparentEgress sends connections made without a proxy through the
// HTTP proxy that dial leads to. It needs root in its network namespace.
func StartTransparentEgress(dial func(context.Context) (net.Conn, error)) (_ *TransparentEgress, err error) {
	names := newNameTable(nameCount)
	// Answers leave with the address the program wanted, which is on no
	// interface: IP_TRANSPARENT allows that.
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		if err := rc.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_IP, unix.IP_TRANSPARENT, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	lc.SetMultipathTCP(false) // sk_lookup hands out plain TCP sockets
	ctx := context.Background()
	ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("transparent egress: listen: %w", err)
	}
	defer func() {
		if err != nil {
			ln.Close()
		}
	}()
	// The port is also the source of the answers.
	pc, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort(transparentDNS.String(), "53"))
	if err != nil {
		return nil, fmt.Errorf("transparent egress: dns: %w", err)
	}
	dns := pc.(*net.UDPConn)
	defer func() {
		if err != nil {
			dns.Close()
		}
	}()
	dnsConn := ipv4.NewPacketConn(dns)
	if err := dnsConn.SetControlMessage(ipv4.FlagDst, true); err != nil {
		return nil, fmt.Errorf("transparent egress: dns: %w", err)
	}
	link, err := attachLookup(ln.(*net.TCPListener), dns)
	if err != nil {
		return nil, fmt.Errorf("transparent egress: %w", err)
	}
	if err := routeTransparent(); err != nil {
		unix.Close(link)
		return nil, fmt.Errorf("transparent egress: routes: %w", err)
	}
	t := &TransparentEgress{
		fwd: newTransparentForwarder(ln, names, dial), dns: dns, link: link, done: make(chan struct{}),
	}
	go func() {
		defer close(t.done)
		serveNames(dnsConn, names)
	}()
	return t, nil
}

// Close ends the connections and stops taking new ones.
func (t *TransparentEgress) Close() error {
	err := errors.Join(unix.Close(t.link), t.dns.Close(), t.fwd.Close())
	<-t.done
	return err
}

func serveNames(conn *ipv4.PacketConn, names *nameTable) {
	buf := make([]byte, 1500)
	for {
		n, cm, from, err := conn.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil || cm == nil {
			continue
		}
		if resp := names.answer(buf[:n]); resp != nil {
			// A lost answer is asked for again.
			_, _ = conn.WriteTo(resp, &ipv4.ControlMessage{Src: cm.Dst}, from)
		}
	}
}

// UseTransparentDNS makes resolv.conf name the agent's DNS server, unless it
// names one already.
func UseTransparentDNS(path string) error {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "nameserver" {
			return nil
		}
	}
	return os.WriteFile(path, []byte("# Written by the Safepit guest agent. It answers with addresses of its own; the\n"+
		"# host's egress proxy looks the names up when something connects to them.\n"+
		"nameserver "+transparentDNS.String()+"\n"), 0o644)
}

// routeTransparent adds, for IPv4:
//
//	ip route add local default dev lo src 127.0.0.1 table 3128
//	ip route add throw 10.0.0.0/8 table 3128, and so on for notPublic
//	ip rule add ipproto tcp lookup 3128 pref 40000
//	ip rule add ipproto udp dport 53 lookup 3128 pref 40000
func routeTransparent() error {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	u32 := func(v uint32) []byte { return binary.NativeEndian.AppendUint32(nil, v) }
	// struct rtmsg, and struct fib_rule_hdr with the same layout: family,
	// dst_len, src_len, tos, table, protocol, scope, type, flags.
	header := func(protocol, scope, typ byte) []byte {
		return append([]byte{unix.AF_INET, 0, 0, 0, unix.RT_TABLE_UNSPEC, protocol, scope, typ}, u32(0)...)
	}
	route := header(unix.RTPROT_BOOT, unix.RT_SCOPE_HOST, unix.RTN_LOCAL)
	route = appendAttr(route, unix.RTA_TABLE, u32(transparentTable))
	route = appendAttr(route, unix.RTA_OIF, u32(uint32(lo.Index)))
	route = appendAttr(route, unix.RTA_PREFSRC, []byte{127, 0, 0, 1})
	if err := netlinkAdd(fd, unix.RTM_NEWROUTE, route); err != nil {
		return err
	}
	// Without these a private address would hang instead of being unreachable.
	for _, n := range notPublic {
		dst := n.Addr().As4()
		b := header(unix.RTPROT_BOOT, unix.RT_SCOPE_UNIVERSE, unix.RTN_THROW)
		b[1] = byte(n.Bits())
		b = appendAttr(b, unix.RTA_TABLE, u32(transparentTable))
		if err := netlinkAdd(fd, unix.RTM_NEWROUTE, appendAttr(b, unix.RTA_DST, dst[:])); err != nil {
			return err
		}
	}
	rule := func(proto byte) []byte {
		b := header(0, 0, unix.FR_ACT_TO_TBL)
		b = appendAttr(b, unix.FRA_TABLE, u32(transparentTable))
		b = appendAttr(b, unix.FRA_PRIORITY, u32(transparentPrio))
		return appendAttr(b, unix.FRA_IP_PROTO, []byte{proto})
	}
	if err := netlinkAdd(fd, unix.RTM_NEWRULE, rule(unix.IPPROTO_TCP)); err != nil {
		return err
	}
	port53 := binary.NativeEndian.AppendUint16(binary.NativeEndian.AppendUint16(nil, 53), 53)
	return netlinkAdd(fd, unix.RTM_NEWRULE, appendAttr(rule(unix.IPPROTO_UDP), unix.FRA_DPORT_RANGE, port53))
}

func appendAttr(b []byte, typ uint16, v []byte) []byte {
	b = binary.NativeEndian.AppendUint16(b, uint16(unix.SizeofRtAttr+len(v)))
	b = binary.NativeEndian.AppendUint16(b, typ)
	b = append(b, v...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// netlinkAdd sends one creating request and waits for its acknowledgement.
// What exists already is fine.
func netlinkAdd(fd int, typ uint16, body []byte) error {
	b := binary.NativeEndian.AppendUint32(nil, uint32(unix.SizeofNlMsghdr+len(body)))
	b = binary.NativeEndian.AppendUint16(b, typ)
	b = binary.NativeEndian.AppendUint16(b, unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL)
	b = append(b, make([]byte, 8)...) // sequence, port
	b = append(b, body...)
	if err := unix.Sendto(fd, b, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	buf := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	if err != nil {
		return err
	}
	if n < unix.SizeofNlMsghdr+4 || binary.NativeEndian.Uint16(buf[4:]) != unix.NLMSG_ERROR {
		return errors.New("netlink: unexpected answer")
	}
	errno := unix.Errno(-int32(binary.NativeEndian.Uint32(buf[unix.SizeofNlMsghdr:])))
	if errno != 0 && errno != unix.EEXIST {
		return errno
	}
	return nil
}

// attachLookup loads the program with its two sockets and attaches it to this
// network namespace. It stays while the returned link is open.
func attachLookup(ln *net.TCPListener, dns *net.UDPConn) (link int, err error) {
	sockets, err := bpf(unix.BPF_MAP_CREATE, &struct{ typ, keySize, valueSize, maxEntries, flags uint32 }{
		unix.BPF_MAP_TYPE_SOCKMAP, 4, 8, 2, 0,
	})
	if err != nil {
		return -1, fmt.Errorf("bpf map: %w", err)
	}
	defer unix.Close(sockets)
	for i, c := range []syscall.Conn{ln, dns} {
		rc, err := c.SyscallConn()
		if err != nil {
			return -1, err
		}
		key, value := uint32(i), uint64(0)
		var uerr error
		err = rc.Control(func(fd uintptr) {
			value = uint64(fd)
			_, uerr = bpf(unix.BPF_MAP_UPDATE_ELEM, &struct {
				fd, _      uint32
				key, value unsafe.Pointer
				flags      uint64
			}{fd: uint32(sockets), key: unsafe.Pointer(&key), value: unsafe.Pointer(&value)})
		})
		if err = errors.Join(err, uerr); err != nil {
			return -1, fmt.Errorf("bpf map: %w", err)
		}
	}

	prog := lookupProgram(int32(sockets))
	license := []byte("Apache-2.0\x00")
	verdict := make([]byte, 16<<10)
	load := struct {
		typ, insnCount          uint32
		insns, license          unsafe.Pointer
		logLevel, logSize       uint32
		log                     unsafe.Pointer
		kernVersion, flags      uint32
		name                    [16]byte
		ifindex, expectedAttach uint32
	}{
		typ: unix.BPF_PROG_TYPE_SK_LOOKUP, insnCount: uint32(len(prog)), insns: unsafe.Pointer(&prog[0]), license: unsafe.Pointer(&license[0]),
		name: [16]byte{'s', 'a', 'f', 'e', 'p', 'i', 't'}, expectedAttach: unix.BPF_SK_LOOKUP,
	}
	fd, err := bpf(unix.BPF_PROG_LOAD, &load)
	if err != nil { // again, for the reason
		load.logLevel, load.logSize, load.log = 1, uint32(len(verdict)), unsafe.Pointer(&verdict[0])
		fd, err = bpf(unix.BPF_PROG_LOAD, &load)
	}
	if err != nil {
		return -1, fmt.Errorf("bpf program: %w: %s", err, unix.ByteSliceToString(verdict))
	}
	defer unix.Close(fd)

	ns, err := os.Open("/proc/self/ns/net")
	if err != nil {
		return -1, err
	}
	defer ns.Close()
	link, err = bpf(unix.BPF_LINK_CREATE, &struct{ prog, target, attach, flags uint32 }{
		uint32(fd), uint32(ns.Fd()), unix.BPF_SK_LOOKUP, 0,
	})
	if err != nil {
		return -1, fmt.Errorf("bpf link: %w", err)
	}
	return link, nil
}

// bpf is the bpf system call. attr is the part of union bpf_attr of cmd.
func bpf[T any](cmd int, attr *T) (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(cmd), uintptr(unsafe.Pointer(attr)), unsafe.Sizeof(*attr))
	if errno != 0 {
		return -1, errno
	}
	unix.CloseOnExec(int(r))
	return int(r), nil
}

// bpfInsn is struct bpf_insn. regs has the source register in the high half,
// the destination in the low one (little endian, as amd64 and arm64 are).
type bpfInsn struct {
	op, regs uint8
	off      int16
	imm      int32
}

// lookupProgram is, in C:
//
//	if (ctx->family != AF_INET) return SK_PASS;
//	__u32 ip = bpf_ntohl(ctx->local_ip4), key;
//	if (ip is not public) return SK_PASS;
//	if (ctx->protocol == IPPROTO_TCP) key = 0;
//	else if (ctx->protocol == IPPROTO_UDP && ctx->local_port == 53) key = 1;
//	else return SK_PASS;
//	struct bpf_sock *sk = bpf_map_lookup_elem(&sockets, &key);
//	if (sk) { bpf_sk_assign(ctx, sk, 0); bpf_sk_release(sk); }
//	return SK_PASS;
func lookupProgram(sockets int32) []bpfInsn {
	const (
		movReg, movImm = unix.BPF_ALU64 | unix.BPF_MOV | unix.BPF_X, unix.BPF_ALU64 | unix.BPF_MOV | unix.BPF_K
		load32         = unix.BPF_LDX | unix.BPF_MEM | unix.BPF_W
		store32        = unix.BPF_ST | unix.BPF_MEM | unix.BPF_W
		jeq, jne       = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, unix.BPF_JMP | unix.BPF_JNE | unix.BPF_K
		jge            = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		call, exit     = unix.BPF_JMP | unix.BPF_CALL, unix.BPF_JMP | unix.BPF_EXIT

		// Helpers, from enum bpf_func_id.
		mapLookupElem, skRelease, skAssign = 1, 86, 124

		// Offsets in struct bpf_sk_lookup.
		family, protocol, localIP4, localPort = 8, 12, 40, 60
		pass                                  = -1 // a jump to the end
	)
	p := []bpfInsn{
		{movReg, 0x16, 0, 0}, // r6 = ctx
		{load32, 0x62, family, 0},
		{jne, 0x02, pass, unix.AF_INET},
		{load32, 0x62, localIP4, 0},
		{unix.BPF_ALU | unix.BPF_END | unix.BPF_TO_BE, 0x02, 0, 32},
	}
	for _, n := range notPublic {
		shift := int32(32 - n.Bits())
		b := n.Addr().As4()
		p = append(p,
			bpfInsn{movReg, 0x23, 0, 0}, // r3 = r2
			bpfInsn{unix.BPF_ALU64 | unix.BPF_RSH | unix.BPF_K, 0x03, 0, shift},
			bpfInsn{jeq, 0x03, pass, int32(binary.BigEndian.Uint32(b[:]) >> shift)})
	}
	p = append(p,
		bpfInsn{unix.BPF_ALU64 | unix.BPF_RSH | unix.BPF_K, 0x02, 0, 28},
		bpfInsn{jge, 0x02, pass, 14}, // multicast and above
		bpfInsn{store32, 0x0a, -4, 0},
		bpfInsn{load32, 0x62, protocol, 0},
		bpfInsn{jeq, 0x02, 4, unix.IPPROTO_TCP}, // to the lookup
		bpfInsn{jne, 0x02, pass, unix.IPPROTO_UDP},
		bpfInsn{load32, 0x62, localPort, 0},
		bpfInsn{jne, 0x02, pass, 53},
		bpfInsn{store32, 0x0a, -4, 1},
		bpfInsn{unix.BPF_LD | unix.BPF_DW | unix.BPF_IMM, unix.BPF_PSEUDO_MAP_FD<<4 | 1, 0, sockets},
		bpfInsn{},
		bpfInsn{movReg, 0xa2, 0, 0},
		bpfInsn{unix.BPF_ALU64 | unix.BPF_ADD | unix.BPF_K, 0x02, 0, -4},
		bpfInsn{call, 0, 0, mapLookupElem},
		bpfInsn{jeq, 0x00, pass, 0},
		bpfInsn{movReg, 0x07, 0, 0}, // r7 = sk
		bpfInsn{movReg, 0x61, 0, 0},
		bpfInsn{movReg, 0x72, 0, 0},
		bpfInsn{movImm, 0x03, 0, 0},
		bpfInsn{call, 0, 0, skAssign},
		bpfInsn{movReg, 0x71, 0, 0},
		bpfInsn{call, 0, 0, skRelease},
	)
	end := len(p)
	for i := range p {
		if op := p[i].op; (op == jeq || op == jne || op == jge) && p[i].off == pass {
			p[i].off = int16(end - i - 1)
		}
	}
	return append(p, bpfInsn{movImm, 0x00, 0, 1 /* SK_PASS */}, bpfInsn{exit, 0, 0, 0})
}
