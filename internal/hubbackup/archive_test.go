package hubbackup

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

func sample(t *testing.T, k Key) []byte {
	t.Helper()
	var out bytes.Buffer
	a, err := newWriter(&out, k, Header{HubVersion: "v1.0.0", CreatedAt: time.Unix(1e9, 0), Env: "SECRETS_KEY=very-secret-value\n",
		Schema: Schema{Tables: []Table{{Name: "users"}, {Name: "jobs"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		tw := &tableWriter{a: a, table: i}
		tw.Write(bytes.Repeat([]byte("secret row "), 300_000)) // more than one chunk
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.finish(trailer{Rows: map[string]int64{"users": 2}}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func read(file []byte, recovery string) (map[string]int64, error) {
	a, err := Open(bytes.NewReader(file), recovery)
	if err != nil {
		return nil, err
	}
	return a.Verify()
}

func TestOnlyTheRecoveryKeyOpensIt(t *testing.T) {
	recovery, key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	file := sample(t, key)
	rows, err := read(file, recovery)
	if err != nil || rows["users"] != 2 {
		t.Fatalf("rows %v, err %v", rows, err)
	}
	// Copied off paper: other case, spaces and line breaks.
	if _, err := read(file, " "+strings.ToLower(recovery[:20])+"\n "+strings.ToLower(recovery[20:])+"\n"); err != nil {
		t.Fatalf("a key typed with spaces and in lower case: %v", err)
	}
	for _, leak := range []string{"very-secret-value", "secret row", "SECRETS_KEY", "users", key.Recipient, key.Proof} {
		if bytes.Contains(file, []byte(leak)) {
			t.Errorf("the file shows %q", leak)
		}
	}

	other, _, _ := NewKey()
	typo := []byte(recovery)
	if typo[30] == 'Q' {
		typo[30] = 'P'
	} else {
		typo[30] = 'Q'
	}
	for name, k := range map[string]string{"another key": other, "a typo": string(typo), "nothing": "", "what the Hub keeps": key.Recipient, "the proof": key.Proof} {
		if _, err := read(file, k); err == nil {
			t.Errorf("%s opened it", name)
		}
	}
}

func TestChangedFilesAreRefused(t *testing.T) {
	recovery, key, _ := NewKey()
	file := sample(t, key)
	for _, at := range []int{0, 30, 120, len(file) / 2, len(file) - 1} {
		bad := bytes.Clone(file)
		bad[at] ^= 1
		if _, err := read(bad, recovery); err == nil {
			t.Errorf("a file with byte %d changed was accepted", at)
		}
	}
	for _, n := range []int{0, 10, 200, len(file) / 2, len(file) - 1} {
		if _, err := read(file[:n], recovery); err == nil {
			t.Errorf("a file cut off after %d bytes was accepted", n)
		}
	}
	if _, err := read(append(bytes.Clone(file), "more"...), recovery); err == nil {
		t.Error("a file with something added was accepted")
	}
}

// The recipient only encrypts, so someone could make a file that the recovery key opens. It must not be restored.
func TestForgedBackupsAreRefused(t *testing.T) {
	recovery, key, _ := NewKey()
	for _, proof := range []string{"", "0000", strings.Repeat("0", 64)} {
		_, err := read(sample(t, Key{Recipient: key.Recipient, Proof: proof}), recovery)
		if err == nil || !strings.Contains(err.Error(), "not made by your Hub") {
			t.Errorf("proof %q: %v", proof, err)
		}
	}
	var out bytes.Buffer
	to, _ := age.ParseX25519Recipient(key.Recipient)
	w, _ := age.Encrypt(&out, to)
	w.Write([]byte("not even a backup"))
	w.Close()
	if _, err := read(out.Bytes(), recovery); err == nil {
		t.Error("an encrypted text was accepted as a backup")
	}
}
