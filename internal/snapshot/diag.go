package snapshot

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"time"

	"golang.org/x/sys/unix"
)

// Diag collects the socket table over netlink sock_diag (what `ss` uses).
type Diag struct {
	buf []byte
}

func NewDiag() *Diag { return &Diag{buf: make([]byte, 64<<10)} }

const (
	sockDiagByFamily = 20
	inetDiagInfo     = 2
	nlmsgHdrLen      = 16
	inetDiagMsgLen   = 72
)

func (d *Diag) dump(fd int, family uint8, out []Socket, c *Cost) ([]Socket, error) {
	req := make([]byte, nlmsgHdrLen+56)
	binary.LittleEndian.PutUint32(req[0:], uint32(len(req)))
	binary.LittleEndian.PutUint16(req[4:], sockDiagByFamily)
	binary.LittleEndian.PutUint16(req[6:], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	binary.LittleEndian.PutUint32(req[8:], uint32(family))
	r := req[nlmsgHdrLen:]
	r[0], r[1], r[2] = family, unix.IPPROTO_TCP, 1<<(inetDiagInfo-1)
	binary.LittleEndian.PutUint32(r[4:], 0xffffffff) // all states
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return out, err
	}
	c.Syscalls++
	for {
		n, _, err := unix.Recvfrom(fd, d.buf, 0)
		c.Syscalls++
		if err != nil {
			return out, err
		}
		c.Bytes += n
		b := d.buf[:n]
		for len(b) >= nlmsgHdrLen {
			l := int(binary.LittleEndian.Uint32(b[0:]))
			typ := binary.LittleEndian.Uint16(b[4:])
			if l < nlmsgHdrLen || l > len(b) {
				return out, fmt.Errorf("sock_diag: bad message length %d", l)
			}
			switch typ {
			case unix.NLMSG_DONE:
				return out, nil
			case unix.NLMSG_ERROR:
				return out, fmt.Errorf("sock_diag: netlink error")
			}
			m := b[nlmsgHdrLen:l]
			if len(m) >= inetDiagMsgLen {
				out = append(out, parseDiag(m))
			}
			b = b[(l+3)&^3:]
		}
	}
}

func parseDiag(m []byte) Socket {
	s := Socket{Family: m[0], State: m[1]}
	s.SPort = binary.BigEndian.Uint16(m[4:])
	s.DPort = binary.BigEndian.Uint16(m[6:])
	if s.Family == unix.AF_INET {
		s.Src = netip.AddrFrom4([4]byte(m[8:12]))
		s.Dst = netip.AddrFrom4([4]byte(m[24:28]))
	} else {
		s.Src = netip.AddrFrom16([16]byte(m[8:24])).Unmap()
		s.Dst = netip.AddrFrom16([16]byte(m[24:40])).Unmap()
	}
	s.RecvQ = binary.LittleEndian.Uint32(m[56:])
	s.SendQ = binary.LittleEndian.Uint32(m[60:])
	s.UID = binary.LittleEndian.Uint32(m[64:])
	s.Inode = binary.LittleEndian.Uint32(m[68:])
	s.Full = s.State != 6 && s.State != 3 && s.State != 12
	// rtattrs follow the fixed header
	a := m[inetDiagMsgLen:]
	for len(a) >= 4 {
		al := int(binary.LittleEndian.Uint16(a[0:]))
		at := binary.LittleEndian.Uint16(a[2:])
		if al < 4 || al > len(a) {
			break
		}
		if at == inetDiagInfo && al-4 >= 104 {
			ti := a[4:al]
			s.SRTTUs = binary.LittleEndian.Uint32(ti[68:])
			s.Cwnd = binary.LittleEndian.Uint32(ti[80:])
			s.Retrans = binary.LittleEndian.Uint32(ti[100:])
		}
		a = a[(al+3)&^3:]
	}
	return s
}

// Sockets dumps IPv4 and IPv6 TCP sockets with tcp_info.
func (d *Diag) Sockets() ([]Socket, Cost, error) {
	c := Cost{Method: "sock_diag", StartNs: MonoNow()}
	t0 := time.Now()
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return nil, c, err
	}
	defer unix.Close(fd)
	c.Syscalls += 2
	var out []Socket
	for _, fam := range []uint8{unix.AF_INET, unix.AF_INET6} {
		if out, err = d.dump(fd, fam, out, &c); err != nil {
			return nil, c, err
		}
	}
	c.EndNs = MonoNow()
	c.Wall = time.Since(t0)
	c.Records = len(out)
	return out, c, nil
}
