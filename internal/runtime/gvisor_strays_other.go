//go:build !linux

package runtime

func (g *GVisor) killStrays(string) []string { return nil }
