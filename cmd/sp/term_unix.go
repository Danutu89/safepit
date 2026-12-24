//go:build linux || darwin

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

func isTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), cliTermiosGet)
	return err == nil
}

// readPasswordNoEcho prints prompt, reads one line with terminal echo
// disabled, and restores the terminal before returning, also when a signal
// ends the prompt.
func readPasswordNoEcho(f *os.File, out io.Writer, prompt string) (string, error) {
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, cliTermiosGet)
	if err != nil {
		return "", err
	}
	// Catch the signals before echo goes off: one that arrives in between
	// would otherwise kill the process and leave the terminal without echo.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, unix.SIGTERM, unix.SIGHUP, unix.SIGQUIT)
	defer signal.Stop(sigs)
	noEcho := *old
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, cliTermiosSet, &noEcho); err != nil {
		return "", err
	}
	var once sync.Once
	restore := func() {
		once.Do(func() {
			unix.IoctlSetTermios(fd, cliTermiosSet, old)
		})
	}
	defer restore()

	fmt.Fprint(out, prompt)
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		r := bufio.NewReader(f)
		line, err := r.ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case res := <-ch:
		fmt.Fprintln(out)
		if res.err != nil && len(res.line) == 0 && !errors.Is(res.err, io.EOF) {
			return "", res.err
		}
		return strings.TrimRight(res.line, "\r\n"), nil
	case <-sigs:
		restore()
		fmt.Fprintln(out)
		return "", errors.New("interrupted")
	}
}
