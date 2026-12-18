package auth

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/synthient/cli/internal/output"
	"github.com/zalando/go-keyring"
	"go.mattglei.ch/timber"
)

var (
	errInputCancelled = errors.New("input cancelled")
	errEmptyKey       = errors.New("api key is empty")
	errInterrupted    = errors.New("interrupted")
)

var Command = &cobra.Command{
	Use:   "auth",
	Short: "Login using a Synthient API key",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		styles := output.NewStyles(os.Stdout)
		if flags.logout {
			removed, err := logout()
			if err != nil {
				timber.Fatal(err, "failed to remove api key")
			}
			if removed {
				output.Done(os.Stdout, styles, "Successfully logged out")
			} else {
				output.Warn(os.Stdout, styles, "User is not logged in, no credentials to remove")
			}
			return
		}

		currentKey, err := ReadKeyring()
		if err != nil && !errors.Is(err, keyring.ErrNotFound) {
			timber.Fatal(err, "unexpected error when checking for existing key")
		}

		p := newStdPrompter(styles)
		if currentKey != "" {
			overwrite, err := p.confirm("API key already saved. Do you want to overwrite?")
			if err != nil {
				timber.Fatal(err, "failed to confirm overwriting api key")
			}
			if !overwrite {
				return
			}
		}

		key, err := p.apiKey("Enter your Synthient API key")
		if errors.Is(err, errInterrupted) {
			os.Exit(130)
		}
		if errors.Is(err, errEmptyKey) {
			timber.FatalMsg("Please provide valid key.")
		}
		if err != nil {
			timber.Fatal(err, "reading user input failed")
		}

		err = StoreApiKey(key)
		if err != nil {
			timber.Fatal(err, "failed to store API key")
		}
		output.Done(os.Stdout, styles, "Stored API key encrypted in system keychain")
	},
}

// logout deletes the stored API key. It reports whether a usable key was
// removed; a missing entry is not an error. A legacy empty entry is still
// deleted so the keyring ends up clean.
func logout() (bool, error) {
	key, err := ReadKeyring()
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return false, err
	}
	err = DeleteApiKey()
	if errors.Is(err, keyring.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return key != "", nil
}

// prompter asks simple line-based questions. When in is a terminal, secrets
// are read without echo; otherwise lines are read as-is so piped input works.
type prompter struct {
	in           *bufio.Reader
	out          io.Writer
	styles       output.Styles
	isTerminal   bool
	readPassword func() ([]byte, error)
}

func newStdPrompter(styles output.Styles) *prompter {
	return &prompter{
		in:           bufio.NewReader(os.Stdin),
		out:          os.Stdout,
		styles:       styles,
		isTerminal:   term.IsTerminal(os.Stdin.Fd()),
		readPassword: func() ([]byte, error) { return readPasswordTTY(os.Stdin, os.Stdout) },
	}
}

func (p *prompter) render(title, hint string) {
	line := fmt.Sprintf("%s  %s", p.styles.Accent.Render("◆"), p.styles.Title.Render(title))
	if hint != "" {
		line += " " + p.styles.Muted.Render(hint)
	}
	_, _ = fmt.Fprint(p.out, line+" ")
}

// readLine reads one line, without its line ending. It returns
// errInputCancelled when input ends before anything was typed.
func (p *prompter) readLine() (string, error) {
	line, err := p.in.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && line != "" {
			return strings.TrimRight(line, "\r\n"), nil
		}
		if errors.Is(err, io.EOF) {
			return "", errInputCancelled
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// confirm asks a yes/no question that defaults to no. Input that ends without
// an answer also counts as no.
func (p *prompter) confirm(question string) (bool, error) {
	p.render(question, "[y/N]")
	answer, err := p.readLine()
	if !p.isTerminal {
		_, _ = fmt.Fprintln(p.out)
	}
	if errors.Is(err, errInputCancelled) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return parseConfirm(answer), nil
}

func parseConfirm(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// apiKey asks for a secret. Terminal input is not echoed. The result is
// trimmed and errEmptyKey is returned when nothing remains.
func (p *prompter) apiKey(title string) (string, error) {
	p.render(title+":", "")
	var (
		raw string
		err error
	)
	if p.isTerminal {
		var b []byte
		b, err = p.readPassword()
		raw = string(b)
		if errors.Is(err, io.EOF) {
			err = errInputCancelled
		}
	} else {
		raw, err = p.readLine()
	}
	// Neither a no-echo terminal nor piped input shows the Enter keypress.
	_, _ = fmt.Fprintln(p.out)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", errEmptyKey
	}
	return key, nil
}

// Control bytes handled while reading a secret in raw mode.
const (
	keyCtrlC     = 0x03
	keyCtrlD     = 0x04
	keyBackspace = 0x08
	keyCtrlU     = 0x15
	keyEscape    = 0x1b
	keyDelete    = 0x7f
)

// readSecretLine reads one line of keystrokes from a terminal in raw mode,
// doing the line editing a cooked terminal would: Backspace/Delete remove a
// byte, Ctrl+U clears the line, Ctrl+C interrupts and Ctrl+D on an empty line
// ends input. Other control bytes, including escape sequences such as arrow
// keys, are dropped.
//
// term.ReadPassword is not used because on Unix it treats a zero-byte read as
// "no data yet" rather than EOF, so Ctrl+D on an empty line spins forever.
func readSecretLine(r io.Reader) ([]byte, error) {
	var (
		buf    [1]byte
		line   []byte
		escape bool
	)
	for {
		n, err := r.Read(buf[:])
		if n == 1 {
			c := buf[0]
			switch {
			case escape:
				// CSI/SS3 sequences end with a byte in 0x40..0x7e.
				if c >= 0x40 && c <= 0x7e && c != '[' && c != 'O' {
					escape = false
				}
			case c == '\r' || c == '\n':
				return line, nil
			case c == keyCtrlC:
				clear(line)
				return nil, errInterrupted
			case c == keyCtrlD:
				if len(line) == 0 {
					return nil, io.EOF
				}
			case c == keyBackspace || c == keyDelete:
				if len(line) > 0 {
					line = line[:len(line)-1]
				}
			case c == keyCtrlU:
				clear(line)
				line = line[:0]
			case c == keyEscape:
				escape = true
			case c < 0x20:
				// ignore other control bytes
			default:
				line = append(line, c)
			}
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
	}
}

// readPasswordTTY reads a secret from the terminal `in` without echoing it. The
// terminal is put in raw mode for the read and always restored, including
// when the process is signalled meanwhile.
func readPasswordTTY(in *os.File, out io.Writer) ([]byte, error) {
	fd := in.Fd()
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, fmt.Errorf("enabling raw terminal mode: %w", err)
	}
	restore := sync.OnceFunc(func() { _ = term.Restore(fd, state) })
	defer restore()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	defer func() {
		signal.Stop(sigs)
		close(done)
	}()
	go func() {
		select {
		case sig := <-sigs:
			restore()
			_, _ = fmt.Fprintln(out)
			code := 1
			if s, ok := sig.(syscall.Signal); ok {
				code = 128 + int(s)
			}
			os.Exit(code)
		case <-done:
		}
	}()

	return readSecretLine(in)
}
