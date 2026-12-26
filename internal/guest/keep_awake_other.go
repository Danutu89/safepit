//go:build !unix

package guest

func keepAwakeFiles(string) []string { return nil }

func (s *Server) keptAwake() int { return 0 }
