package auth

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/synthient/cli/internal/output"
	"github.com/zalando/go-keyring"
)

func newTestPrompter(input string) (*prompter, *bytes.Buffer) {
	var out bytes.Buffer
	return &prompter{
		in:     bufio.NewReader(strings.NewReader(input)),
		out:    &out,
		styles: output.Styles{},
	}, &out
}

func TestParseConfirm(t *testing.T) {
	cases := map[string]bool{
		"y":      true,
		"Y":      true,
		"yes":    true,
		"YES":    true,
		"Yes":    true,
		"  y  ":  true,
		"":       false,
		"n":      false,
		"no":     false,
		"N":      false,
		"yep":    false,
		"ye":     false,
		"y y":    false,
		"true":   false,
		"\t\n":   false,
		"nope":   false,
		" yes\r": true,
	}
	for in, want := range cases {
		if got := parseConfirm(in); got != want {
			t.Errorf("parseConfirm(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestConfirm(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{"yes", "y\n", true},
		{"yes uppercase", "YES\n", true},
		{"yes crlf", "yes\r\n", true},
		{"no", "n\n", false},
		{"default on empty line", "\n", false},
		{"default on EOF", "", false},
		{"yes without newline", "y", true},
		{"garbage", "maybe\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, out := newTestPrompter(tc.input)
			got, err := p.confirm("Overwrite?")
			if err != nil {
				t.Fatalf("confirm returned error: %v", err)
			}
			if got != tc.want {
				t.Errorf("confirm(%q) = %v, want %v", tc.input, got, tc.want)
			}
			if s := out.String(); !strings.Contains(s, "◆") || !strings.Contains(s, "Overwrite?") || !strings.Contains(s, "[y/N]") {
				t.Errorf("prompt output %q missing marker, question or hint", s)
			}
		})
	}
}

func TestConfirmThenKeyFromSamePipe(t *testing.T) {
	p, _ := newTestPrompter("y\n  sk_live_123  \n")
	ok, err := p.confirm("Overwrite?")
	if err != nil || !ok {
		t.Fatalf("confirm = %v, %v; want true, nil", ok, err)
	}
	key, err := p.apiKey("Enter your Synthient API key")
	if err != nil {
		t.Fatalf("apiKey returned error: %v", err)
	}
	if key != "sk_live_123" {
		t.Errorf("apiKey = %q, want %q", key, "sk_live_123")
	}
}

func TestAPIKeyNonTerminal(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{"plain", "abc123\n", "abc123", nil},
		{"trims spaces", "   abc123 \t\n", "abc123", nil},
		{"trims crlf", "abc123\r\n", "abc123", nil},
		{"no trailing newline", "abc123", "abc123", nil},
		{"only first line", "abc\ndef\n", "abc", nil},
		{"empty line", "\n", "", errEmptyKey},
		{"whitespace only", "   \t \n", "", errEmptyKey},
		{"EOF", "", "", errInputCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, out := newTestPrompter(tc.input)
			got, err := p.apiKey("Enter your Synthient API key")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("apiKey error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("apiKey = %q, want %q", got, tc.want)
			}
			s := out.String()
			if !strings.Contains(s, "Enter your Synthient API key:") {
				t.Errorf("prompt output %q missing title", s)
			}
			if !strings.HasSuffix(s, "\n") {
				t.Errorf("prompt output %q should end with a newline", s)
			}
			if tc.want != "" && strings.Contains(s, tc.want) {
				t.Errorf("prompt output %q leaks the key", s)
			}
		})
	}
}

func TestAPIKeyTerminal(t *testing.T) {
	cases := []struct {
		name    string
		read    []byte
		readErr error
		want    string
		wantErr error
	}{
		{"plain", []byte("abc123"), nil, "abc123", nil},
		{"trims", []byte("  abc123 "), nil, "abc123", nil},
		{"empty", []byte(""), nil, "", errEmptyKey},
		{"ctrl+d", nil, io.EOF, "", errInputCancelled},
		{"other error", nil, io.ErrClosedPipe, "", io.ErrClosedPipe},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, out := newTestPrompter("must not be read\n")
			p.isTerminal = true
			p.readPassword = func() ([]byte, error) { return tc.read, tc.readErr }
			got, err := p.apiKey("Enter your Synthient API key")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("apiKey error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("apiKey = %q, want %q", got, tc.want)
			}
			if !strings.HasSuffix(out.String(), "\n") {
				t.Errorf("prompt output %q should end with a newline", out.String())
			}
		})
	}
}

// byteReader returns one byte per Read, like a raw terminal, then err (or
// io.ErrNoProgress when err is nil) once the bytes are used up.
type byteReader struct {
	data []byte
	err  error
}

func (r *byteReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.ErrNoProgress
	}
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

func TestReadSecretLine(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		err     error
		want    string
		wantErr error
	}{
		{"enter cr", "abc\r", nil, "abc", nil},
		{"enter lf", "abc\n", nil, "abc", nil},
		{"stops at enter", "abc\rdef\r", nil, "abc", nil},
		{"backspace", "abx\x08c\r", nil, "abc", nil},
		{"delete", "abx\x7fc\r", nil, "abc", nil},
		{"backspace on empty", "\x7f\x7fabc\r", nil, "abc", nil},
		{"ctrl+u", "wrong\x15abc\r", nil, "abc", nil},
		{"arrow keys dropped", "a\x1b[Db\x1b[1;5Cc\r", nil, "abc", nil},
		{"ss3 dropped", "a\x1bOPbc\r", nil, "abc", nil},
		{"bracketed paste", "\x1b[200~abc\x1b[201~\r", nil, "abc", nil},
		{"other control bytes dropped", "a\x01b\x02c\r", nil, "abc", nil},
		{"ctrl+c", "abc\x03", nil, "", errInterrupted},
		{"ctrl+d on empty", "\x04", nil, "", io.EOF},
		{"ctrl+d mid-line ignored", "ab\x04c\r", nil, "abc", nil},
		{"eof after data", "abc", io.EOF, "abc", nil},
		{"eof on empty", "", io.EOF, "", io.EOF},
		{"read error", "ab", io.ErrClosedPipe, "", io.ErrClosedPipe},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readSecretLine(&byteReader{data: []byte(tc.input), err: tc.err})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("readSecretLine error = %v, want %v", err, tc.wantErr)
			}
			if string(got) != tc.want {
				t.Errorf("readSecretLine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeleteApiKey(t *testing.T) {
	keyring.MockInit()

	if err := DeleteApiKey(); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("DeleteApiKey on empty keyring = %v, want ErrNotFound", err)
	}
	if err := StoreApiKey("abc"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteApiKey(); err != nil {
		t.Fatalf("DeleteApiKey = %v, want nil", err)
	}
	if _, err := ReadKeyring(); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("ReadKeyring after delete = %v, want ErrNotFound", err)
	}
}

func TestReadKeyringTreatsEmptyAsNotFound(t *testing.T) {
	keyring.MockInit()
	if err := StoreApiKey(""); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyring(); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("ReadKeyring with empty entry = %v, want ErrNotFound", err)
	}
}

func TestLogout(t *testing.T) {
	t.Setenv("SYNTHIENT_API_KEY", "")
	t.Chdir(t.TempDir()) // keep a stray .env from supplying credentials

	t.Run("removes stored key", func(t *testing.T) {
		keyring.MockInit()
		if err := StoreApiKey("abc"); err != nil {
			t.Fatal(err)
		}
		removed, err := logout()
		if err != nil || !removed {
			t.Fatalf("logout = %v, %v; want true, nil", removed, err)
		}
		if _, err := keyring.Get(keyring_service_name, keyring_key_name); !errors.Is(err, keyring.ErrNotFound) {
			t.Fatalf("keyring entry still present: %v", err)
		}
		if _, err := ReadCredentials(); !errors.Is(err, ErrNoCredentials) {
			t.Fatalf("ReadCredentials after logout = %v, want ErrNoCredentials", err)
		}
	})

	t.Run("not logged in", func(t *testing.T) {
		keyring.MockInit()
		removed, err := logout()
		if err != nil || removed {
			t.Fatalf("logout = %v, %v; want false, nil", removed, err)
		}
	})

	t.Run("cleans legacy empty entry", func(t *testing.T) {
		keyring.MockInit()
		if err := keyring.Set(keyring_service_name, keyring_key_name, ""); err != nil {
			t.Fatal(err)
		}
		removed, err := logout()
		if err != nil || removed {
			t.Fatalf("logout = %v, %v; want false, nil", removed, err)
		}
		if _, err := keyring.Get(keyring_service_name, keyring_key_name); !errors.Is(err, keyring.ErrNotFound) {
			t.Fatalf("legacy empty entry not deleted: %v", err)
		}
	})

	t.Run("keyring failure", func(t *testing.T) {
		boom := errors.New("dbus unavailable")
		keyring.MockInitWithError(boom)
		t.Cleanup(keyring.MockInit)
		if _, err := logout(); !errors.Is(err, boom) {
			t.Fatalf("logout error = %v, want %v", err, boom)
		}
	})
}

func TestReadCredentialsEmptyKeyringEntry(t *testing.T) {
	t.Setenv("SYNTHIENT_API_KEY", "")
	t.Chdir(t.TempDir())
	keyring.MockInit()
	if err := keyring.Set(keyring_service_name, keyring_key_name, ""); err != nil {
		t.Fatal(err)
	}
	if creds, err := ReadCredentials(); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("ReadCredentials = %+v, %v; want ErrNoCredentials", creds, err)
	}
}
