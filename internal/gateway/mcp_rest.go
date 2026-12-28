package gateway

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// How to get the rest of an output that didn't fit. The SDKs say the same
// (restOf in tools.ts, rest_of in tools.py).

var (
	// readsFiles is a command that only shows files: no pipe, no other command
	// after it, and nothing that the shell replaces with an output.
	readsFiles = regexp.MustCompile(`^(?:cd[ \t]+([^\s|;&<>()$` + "`" + `]+)[ \t]*&&[ \t]*)?(cat|head|tail|sed|nl)[ \t]+([^|;&<>()$` + "`" + `\n]+)$`)
	// plainPath means the same to the shell and to read_file.
	plainPath = regexp.MustCompile(`^[\w./+@%,:=][\w./+@%,:=-]*$`)
)

// restOf says how to get what is missing from the output of a, of which head is
// what is there before the gap.
func restOf(a toolArgs, head string) string {
	m := readsFiles.FindStringSubmatch(strings.TrimSpace(a.Command))
	if m == nil {
		return "for the rest print less (grep, tail), or send it to a file (command > /tmp/out 2>&1) and use read_file"
	}
	if file := below(below(a.Cwd, m[1]), m[3]); m[2] == "cat" && plainPath.MatchString(m[3]) && plainPath.MatchString(file) &&
		(m[1] == "" || plainPath.MatchString(m[1])) &&
		(a.User == "" || path.IsAbs(file)) { // a user's commands start in their home, read_file in the workdir
		return fmt.Sprintf("read_file with path=%s and offset=%d goes on from the gap, and grep -n finds a line", file, 1+strings.Count(head, "\n"))
	}
	return "it comes from a file: read_file with offset and limit shows any part of it, and grep -n finds a line"
}

// below is where file is for a command that runs in dir. It keeps "..", which
// may go through a link.
func below(dir, file string) string {
	switch {
	case dir == "" || path.IsAbs(file):
		return file
	case file == "":
		return dir
	}
	return strings.TrimRight(dir, "/") + "/" + file
}

// shellPath is file as an argument in a command.
func shellPath(file string) string {
	if strings.HasPrefix(file, "-") {
		file = "./" + file
	}
	if plainPath.MatchString(file) {
		return file
	}
	return "'" + strings.ReplaceAll(file, "'", `'\''`) + "'"
}
