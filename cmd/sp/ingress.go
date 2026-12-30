package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"strconv"

	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
)

// ingressFlags are the flags of a node for the sockets of sp create --ingress.
func ingressFlags(f *flag.FlagSet, c *node.IngressConfig) {
	f.StringVar(&c.Dir, "ingress-dir", "", "directory for the ingress sockets of sandboxes; made if missing, and closed to other users (default <data-dir>/ingress)")
	f.StringVar(&c.Group, "ingress-group", "", "group, a name or a number, that may connect to the ingress sockets, such as that of the reverse proxy (default: only the user of this process)")
	f.Func("ingress-mode", "mode of the ingress sockets, in octal (default 0660 with --ingress-group, else 0600)", func(s string) error {
		m, err := strconv.ParseUint(s, 8, 9)
		if err != nil || m == 0 {
			return errors.New("want an octal mode such as 0660")
		}
		c.Mode = fs.FileMode(m)
		return nil
	})
	f.IntVar(&c.MaxConns, "ingress-max-conns", 0, fmt.Sprintf("open connections that each ingress socket takes at most (0 = the default, %d)", node.DefaultIngressConns))
}

// sayIngress says where the socket of a new sandbox is. The id alone doesn't tell.
func sayIngress(w io.Writer, sb proto.Sandbox) {
	if sb.Ingress != nil {
		fmt.Fprintf(w, "port %d is at %s on %s\n", sb.Ingress.Port, sanitizeCell(sb.Ingress.Socket), sanitizeCell(sb.NodeID))
	}
}
