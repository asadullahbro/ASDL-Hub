package hubbackup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"filippo.io/age"
)

// Format is the version of what is inside a backup. A Hub only restores formats it knows.
const Format = 1

const (
	headerName = "hub.json"
	endName    = "end.json"
	chunkSize  = 1 << 20
)

// Key is what the Hub keeps of a recovery key: enough to make backups, not to open them.
type Key struct {
	Recipient string // encrypts
	// Proof goes inside every backup. It is derived from the recovery key, so a file made by someone who only got hold
	// of the recipient (which encrypts, but isn't secret by design) is recognised as not the Hub's own.
	Proof string
}

// ID is a short name for the key, to tell which one opens a backup.
func (k Key) ID() string {
	sum := sha256.Sum256([]byte(k.Recipient))
	return hex.EncodeToString(sum[:4])
}

// NewKey makes a recovery key: 256 random bits, written as text with a checksum that catches typing mistakes.
func NewKey() (recovery string, key Key, err error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", Key{}, err
	}
	key, err = keyOf(id)
	return id.String(), key, err
}

func keyOf(id *age.X25519Identity) (Key, error) {
	proof, err := hkdf.Key(sha256.New, []byte(id.String()), nil, "asdl-hub/backup-proof/v1", 32)
	if err != nil {
		return Key{}, err
	}
	return Key{Recipient: id.Recipient().String(), Proof: hex.EncodeToString(proof)}, nil
}

func parseKey(recovery string) (*age.X25519Identity, error) {
	// Spaces and line breaks come from copying it off paper or a chat.
	id, err := age.ParseX25519Identity(strings.ToUpper(strings.Join(strings.Fields(recovery), "")))
	if err != nil {
		return nil, errors.New("that is not a recovery key; it starts with AGE-SECRET-KEY-1, and every character matters")
	}
	return id, nil
}

// Header is the first thing in a backup.
type Header struct {
	Format     int       `json:"format"`
	Proof      string    `json:"proof"`
	HubVersion string    `json:"hub_version"`
	CreatedAt  time.Time `json:"created_at"`
	// Env is the Hub's .env file.
	Env string `json:"env"`
	// Interface and WireGuard are the private network: its name and its configuration, with the private key.
	Interface string `json:"interface,omitempty"`
	WireGuard string `json:"wireguard,omitempty"`
	Schema    Schema `json:"schema"`
}

// FileName is what a backup made at that moment is called.
func FileName(at time.Time) string { return "hub-" + at.UTC().Format("20060102-150405") + ".age" }

// trailer is the last thing in a backup; without it the backup is incomplete.
type trailer struct {
	Rows map[string]int64 `json:"rows"`
}

type archiveWriter struct {
	enc io.WriteCloser
	gz  *gzip.Writer
	tar *tar.Writer
	at  time.Time
}

func newWriter(w io.Writer, k Key, h Header) (*archiveWriter, error) {
	to, err := age.ParseX25519Recipient(k.Recipient)
	if err != nil {
		return nil, err
	}
	enc, err := age.Encrypt(w, to)
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(enc)
	a := &archiveWriter{enc: enc, gz: gz, tar: tar.NewWriter(gz), at: h.CreatedAt}
	h.Format, h.Proof = Format, k.Proof
	return a, a.json(headerName, h)
}

func (a *archiveWriter) file(name string, b []byte) error {
	if err := a.tar.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), ModTime: a.at}); err != nil {
		return err
	}
	_, err := a.tar.Write(b)
	return err
}

func (a *archiveWriter) json(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return a.file(name, b)
}

func (a *archiveWriter) finish(t trailer) error {
	if err := a.json(endName, t); err != nil {
		return err
	}
	return errors.Join(a.tar.Close(), a.gz.Close(), a.enc.Close())
}

// tableWriter cuts one table's rows into tar entries, because tar wants to know the size of each beforehand.
type tableWriter struct {
	a     *archiveWriter
	table int
	n     int
	buf   []byte
}

func chunkPrefix(table int) string { return fmt.Sprintf("data/%d/", table) }

func (t *tableWriter) Write(b []byte) (int, error) {
	t.buf = append(t.buf, b...)
	for len(t.buf) >= chunkSize {
		if err := t.flush(chunkSize); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (t *tableWriter) flush(n int) error {
	if n == 0 {
		return nil
	}
	err := t.a.file(fmt.Sprintf("%s%d", chunkPrefix(t.table), t.n), t.buf[:n])
	t.n++
	t.buf = append(t.buf[:0], t.buf[n:]...)
	return err
}

func (t *tableWriter) Close() error { return t.flush(len(t.buf)) }

// Archive is an opened backup. Its tables can be read once, in order.
type Archive struct {
	Header
	KeyID string
	tar   *tar.Reader
	gz    *gzip.Reader
	next  *tar.Header // read ahead
}

// Open decrypts a backup with the recovery key and checks that it was made by the Hub the key belongs to.
func Open(r io.Reader, recovery string) (*Archive, error) {
	id, err := parseKey(recovery)
	if err != nil {
		return nil, err
	}
	key, err := keyOf(id)
	if err != nil {
		return nil, err
	}
	dec, err := age.Decrypt(r, id)
	var other *age.NoIdentityMatchError
	switch {
	case errors.As(err, &other):
		return nil, fmt.Errorf("this recovery key (%s) doesn't open this backup", key.ID())
	case err != nil:
		return nil, errors.New("this is not a Hub backup, or it is damaged")
	}
	damaged := func(err error) error { return fmt.Errorf("the backup is damaged: %w", err) }
	gz, err := gzip.NewReader(dec)
	if err != nil {
		return nil, damaged(err)
	}
	a := &Archive{KeyID: key.ID(), tar: tar.NewReader(gz), gz: gz}
	first, err := a.tar.Next()
	if err != nil {
		return nil, damaged(err)
	}
	if first.Name != headerName {
		return nil, errors.New("this is not a Hub backup")
	}
	if err := json.NewDecoder(a.tar).Decode(&a.Header); err != nil {
		return nil, damaged(err)
	}
	if subtle.ConstantTimeCompare([]byte(a.Proof), []byte(key.Proof)) != 1 {
		return nil, errors.New("this backup was not made by your Hub: someone else wrote it. Do not restore it")
	}
	if a.Format != Format {
		return nil, errors.New("this backup was made by a newer Hub; install that version first")
	}
	return a, a.advance()
}

func (a *Archive) advance() (err error) {
	if a.next, err = a.tar.Next(); err != nil {
		return fmt.Errorf("the backup is damaged or cut off: %w", err)
	}
	return nil
}

// tableReader reads one table's rows from its entries.
type tableReader struct {
	a      *Archive
	prefix string
	err    error
}

func (t *tableReader) Read(b []byte) (int, error) {
	for t.err == nil && strings.HasPrefix(t.a.next.Name, t.prefix) {
		n, err := t.a.tar.Read(b)
		if err == io.EOF {
			t.err = t.a.advance()
			err = nil
		}
		if err != nil {
			t.err = err
		}
		if n > 0 {
			return n, nil
		}
	}
	if t.err != nil {
		return 0, t.err
	}
	return 0, io.EOF
}

func (a *Archive) table(i int) *tableReader { return &tableReader{a: a, prefix: chunkPrefix(i)} }

// end reads what follows the tables, to the last byte, so a cut off or changed file is always noticed.
func (a *Archive) end() (trailer, error) {
	var t trailer
	if a.next.Name != endName {
		return t, fmt.Errorf("the backup is damaged: unexpected %q", a.next.Name)
	}
	if err := json.NewDecoder(a.tar).Decode(&t); err != nil {
		return t, fmt.Errorf("the backup is damaged: %w", err)
	}
	if _, err := a.tar.Next(); err != io.EOF {
		return t, errors.New("the backup is damaged: it goes on after its end")
	}
	if _, err := io.Copy(io.Discard, a.gz); err != nil {
		return t, fmt.Errorf("the backup is damaged: %w", err)
	}
	return t, nil
}

// Verify reads the whole backup without using it, and returns how many rows each table has.
func (a *Archive) Verify() (map[string]int64, error) {
	for i := range a.Schema.Tables {
		if _, err := io.Copy(io.Discard, a.table(i)); err != nil {
			return nil, err
		}
	}
	t, err := a.end()
	return t.Rows, err
}
