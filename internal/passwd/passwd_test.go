package passwd

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

const password = "s3cret-Passw0rd"

func bcryptHash(t *testing.T) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

func ssha512Hash(salt string) []byte {
	h := sha512.New()
	h.Write([]byte(password))
	h.Write([]byte(salt))
	return append(h.Sum(nil), salt...)
}

func sha512Hash() []byte {
	h := sha512.New()
	h.Write([]byte(password))
	return h.Sum(nil)
}

const (
	sha512CryptHash = "$6$Zx9.saltsalt$9Uq3l32gUnpxduLogyYsUQaSQH5hrAQs5R5tKEbMTST9TZOL1kKP0PgIPV6eKpkkKp93XSWWjzB2q6Vt5u4W1."
	sha256CryptHash = "$5$Zx9.saltsalt$poUSdv8wxS8gsx6YwmkTJf.O1XZfg20R/QLH6z2TTJD"
)

// TestShaCryptSpecVectors pins the test vectors of Drepper's SHA-crypt spec,
// including salts longer than 16 bytes and custom rounds.
func TestShaCryptSpecVectors(t *testing.T) {
	for _, tt := range []struct{ hash, pass string }{
		{"$5$saltstring$5B8vYYiY.CVt1RlTTf8KbXBH3hsxY/GNooZaBBGWEc5", "Hello world!"},
		{"$6$saltstring$svn8UoSVapNtMuq1ukKS4tPQd8iKwSMHWjl/O817G3uBnIFNjnQJuesI68u4OTLiBFdcbYEdFCoEOfaS35inz1", "Hello world!"},
		{"$6$saltstringsaltstring$e.3mR68CqZEpesEX1HlFZT6sEanSOjM/b5UoDyDo00a8syek2cJldMjrbtKP86.FJvzluVR7nc3DNzelAwTxj.", "Hello world!"},
		{"$5$rounds=10000$saltstringsaltstring$3xv.VbSHBb41AL9AvLeujZkZRBAwqFMz2.opqey6IcA", "Hello world!"},
		{"$6$rounds=10000$saltstringsaltstring$OW1/O6BYHV6BcXZu8QVeXbDWra3Oeqh0sbHbbMCVNSnCM/UrjmM0Dp8vOuZeHBy/YTBmSK6H9qs/y3RnOaw5v.", "Hello world!"},
	} {
		if err := Verify(tt.hash, tt.pass); err != nil {
			t.Errorf("Verify(%q) = %v, want nil", tt.hash, err)
		}
	}
}

func TestVerifyMatch(t *testing.T) {
	bc := bcryptHash(t)
	tests := []struct {
		name, hash string
	}{
		{"bare bcrypt", bc},
		{"BLF-CRYPT", "{BLF-CRYPT}" + bc},
		{"BLF-CRYPT lowercase scheme", "{blf-crypt}" + bc},
		{"SSHA512 b64", "{SSHA512}" + base64.StdEncoding.EncodeToString(ssha512Hash("salt"))},
		{"SSHA512 explicit b64", "{SSHA512.b64}" + base64.StdEncoding.EncodeToString(ssha512Hash("salt"))},
		{"SSHA512 base64 suffix", "{SSHA512.base64}" + base64.StdEncoding.EncodeToString(ssha512Hash("salt"))},
		{"SSHA512 hex lowercase", "{SSHA512.hex}" + hex.EncodeToString(ssha512Hash("salt"))},
		{"SSHA512 HEX uppercase", "{SSHA512.HEX}" + hex.EncodeToString(ssha512Hash("salt"))},
		{"SSHA512 lowercase scheme", "{ssha512}" + base64.StdEncoding.EncodeToString(ssha512Hash("salt"))},
		{"SHA512 b64", "{SHA512}" + base64.StdEncoding.EncodeToString(sha512Hash())},
		{"SHA512 explicit b64", "{SHA512.b64}" + base64.StdEncoding.EncodeToString(sha512Hash())},
		{"SHA512 hex lowercase", "{SHA512.hex}" + hex.EncodeToString(sha512Hash())},
		{"SHA512 HEX uppercase", "{SHA512.HEX}" + hex.EncodeToString(sha512Hash())},
		// SHA-crypt vectors from `openssl passwd -6/-5 -salt Zx9.saltsalt`.
		{"SHA512-CRYPT", "{SHA512-CRYPT}" + sha512CryptHash},
		{"SHA256-CRYPT", "{SHA256-CRYPT}" + sha256CryptHash},
		{"bare SHA512-CRYPT", sha512CryptHash},
		{"CRYPT SHA512", "{CRYPT}" + sha512CryptHash},
		{"CRYPT bcrypt", "{CRYPT}" + bc},
		{"SHA512-CRYPT explicit default rounds", "{SHA512-CRYPT}$6$rounds=5000$Zx9.saltsalt$" + sha512CryptHash[len("$6$Zx9.saltsalt$"):]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Verify(tt.hash, password); err != nil {
				t.Errorf("Verify(%q) = %v, want nil", tt.hash, err)
			}
			if err := Verify(tt.hash, "wrong"); !errors.Is(err, ErrMismatch) {
				t.Errorf("Verify(%q, wrong) = %v, want ErrMismatch", tt.hash, err)
			}
		})
	}
}

func TestVerifyUnsupportedScheme(t *testing.T) {
	for _, hash := range []string{
		"{MD5-CRYPT}$1$salt$digest",
		"{CRYPT}$1$salt$digest",        // MD5 crypt under {CRYPT}
		"{CRYPT}abJnggxhB/yWI",         // traditional DES crypt
		"{SHA512-CRYPT}$5$salt$digest", // payload of the other variant
		"{SSHA512.plain}whatever",      // unknown encoding suffix
		"{BLF-CRYPT.b64}whatever",      // encoding suffix on a crypt-format scheme
		"plaintext",
		"{unterminated",
		"",
		"{}$2y$10$abcdefghijklmnopqrstuv", // empty scheme prefix is not a bare bcrypt hash
	} {
		if err := Verify(hash, password); !errors.Is(err, ErrUnsupportedScheme) {
			t.Errorf("Verify(%q) = %v, want ErrUnsupportedScheme", hash, err)
		}
	}
}

func TestVerifyMalformed(t *testing.T) {
	tests := []struct {
		hash, wantSubstr string
	}{
		{"{SSHA512}!!!not-base64!!!", "SSHA512"},
		{"{SSHA512.hex}zzzz", "SSHA512"},
		{"{SSHA512}" + base64.StdEncoding.EncodeToString([]byte("too short")), "SSHA512"},
		{"{SHA512}" + base64.StdEncoding.EncodeToString([]byte("wrong length")), "SHA512"},
		{"$2a$xx$garbage", "bcrypt"},
		{"{SHA512-CRYPT}$6$saltonly", "SHA-crypt"},
		{"$6$rounds=many$salt$digest", "SHA-crypt"},
	}
	for _, tt := range tests {
		err := Verify(tt.hash, password)
		if err == nil || errors.Is(err, ErrMismatch) || errors.Is(err, ErrUnsupportedScheme) {
			t.Errorf("Verify(%q) = %v, want a structural error", tt.hash, err)
			continue
		}
		if !strings.Contains(err.Error(), tt.wantSubstr) {
			t.Errorf("Verify(%q) error %q lacks scheme context %q", tt.hash, err, tt.wantSubstr)
		}
	}
}

func TestVerifyAny(t *testing.T) {
	good := "{SSHA512}" + base64.StdEncoding.EncodeToString(ssha512Hash("salt"))
	corrupt := "{SSHA512}!!!corrupt!!!"
	unknown := "{MD5-CRYPT}$1$x$y"

	// Diagnostics must cover hashes after a match: the corrupt and unknown
	// entries follow the matching one.
	res := VerifyAny([]string{good, corrupt, unknown}, password)
	if !res.Matched {
		t.Error("Matched = false, want true")
	}
	if res.Unsupported != 1 {
		t.Errorf("Unsupported = %d, want 1", res.Unsupported)
	}
	if len(res.Malformed) != 1 || !strings.Contains(res.Malformed[0], "hash 2") {
		t.Errorf("Malformed = %v, want one entry naming hash 2", res.Malformed)
	}

	res = VerifyAny([]string{good}, "wrong")
	if res.Matched || res.Unsupported != 0 || len(res.Malformed) != 0 {
		t.Errorf("plain mismatch: got %+v, want zero-value diagnostics", res)
	}

	res = VerifyAny(nil, password)
	if res.Matched {
		t.Error("Matched = true for empty hash list, want false")
	}
}

// A password past MaxPasswordLength never matches and is never hashed:
// SHA-crypt's cost is quadratic in the password length.
func TestVerifyRefusesOverlongPassword(t *testing.T) {
	long := strings.Repeat("a", MaxPasswordLength+1)
	for _, h := range []string{sha512CryptHash, sha256CryptHash, "{SHA512-CRYPT}" + sha512CryptHash} {
		if err := Verify(h, long); !errors.Is(err, ErrMismatch) {
			t.Errorf("Verify(%.12s…, over-long) = %v, want ErrMismatch", h, err)
		}
	}
	// At the limit it is still verified normally.
	if err := Verify(sha512CryptHash, strings.Repeat("a", MaxPasswordLength)); !errors.Is(err, ErrMismatch) {
		t.Errorf("password at the limit: %v, want ErrMismatch", err)
	}
}
