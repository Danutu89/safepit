// Package oci downloads a container image from its registry and unpacks it in a
// directory. It needs no container runtime, and trusts neither the registry
// (everything is checked against the digest that names it) nor the image (no
// name or link in a layer leads out of the directory).
package oci

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// Ref names an image in a registry.
type Ref struct {
	Host   string // of the registry, with the port if it is not the usual one
	Repo   string
	Tag    string // empty with a Digest
	Digest string
}

var (
	hostName = regexp.MustCompile(`^(\[[0-9a-fA-F:]+\]|[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?)(:[0-9]{1,5})?$`)
	repoName = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagName  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
	digest   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ParseRef reads what docker pull takes: "alpine", "python:3.12",
// "ghcr.io/owner/image:tag", "image@sha256:…".
func ParseRef(s string) (Ref, error) {
	bad := func(why string) (Ref, error) {
		return Ref{}, fmt.Errorf("image %q: %s (want name[:tag] or registry/name[:tag], as for docker pull)", s, why)
	}
	if len(s) > 512 {
		return Ref{}, fmt.Errorf("the name of the image is too long")
	}
	r := Ref{Host: "docker.io"}
	rest, dg, pinned := strings.Cut(s, "@")
	if pinned {
		if !digest.MatchString(dg) {
			return bad("a digest is sha256: and 64 hex digits")
		}
		r.Digest = dg
	}
	if first, after, ok := strings.Cut(rest, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host, rest = first, after
		if !hostName.MatchString(r.Host) {
			return bad("bad registry")
		}
	}
	if name, tag, ok := strings.Cut(rest, ":"); ok {
		if !tagName.MatchString(tag) {
			return bad("bad tag")
		}
		rest, r.Tag = name, tag
	}
	if r.Digest != "" {
		r.Tag = "" // the digest says it all
	} else if r.Tag == "" {
		r.Tag = "latest"
	}
	if r.Host == "docker.io" || r.Host == "index.docker.io" {
		r.Host = "docker.io"
		if !strings.Contains(rest, "/") {
			rest = "library/" + rest
		}
	}
	if len(rest) > 255 || !repoName.MatchString(rest) {
		return bad("bad name")
	}
	r.Repo = rest
	return r, nil
}

func (r Ref) String() string {
	if r.Digest != "" {
		return r.Host + "/" + r.Repo + "@" + r.Digest
	}
	return r.Host + "/" + r.Repo + ":" + r.Tag
}

// base is where the API of the registry is. Only one on this machine may speak
// plain http, as with docker.
func (r Ref) base() string {
	host := r.Host
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	if isLoopback(host) {
		return "http://" + host + "/v2/"
	}
	return "https://" + host + "/v2/"
}

func isLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}
