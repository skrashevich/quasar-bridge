package plugins

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"unicode/utf8"
)

// Verify streams a bounded file. No program is run during validation.
func (a Artifact) Verify(target string, r io.Reader) error {
	return a.verifyTo(target, r, io.Discard)
}

func (a Artifact) verifyTo(target string, r io.Reader, w io.Writer) error {
	return a.unpackTo(target, r, w, "")
}

func (a Artifact) maxSize() int64 {
	if a.Format == "tar.gz" {
		return maxBundleBytes
	}
	return maxArtifactBytes
}

func (a Artifact) unpackTo(target string, r io.Reader, w io.Writer, dest string) error {
	if a.Size < 1 || a.Size > a.maxSize() || !ValidSHA256(a.SHA256) {
		return errors.New("invalid plugin file size or SHA-256")
	}
	h := sha256.New()
	limited := &io.LimitedReader{R: r, N: a.Size}
	body := io.TeeReader(limited, io.MultiWriter(h, w))
	if a.Format != "" {
		if err := a.unpack(target, body, dest); err != nil {
			return err
		}
	} else if err := ValidateArtifact(target, body); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	// Check EOF separately so a chunked response can never write a byte
	// beyond the declared size into the staging file.
	var extra [1]byte
	_, err := io.ReadFull(r, extra[:])
	if limited.N != 0 || err != io.EOF || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return errors.New("plugin file size or SHA-256 mismatch")
	}
	return nil
}

// ValidateArtifact checks the file format, not the behavior of a program.
// The caller supplies a bounded reader. For a manifest entry use Artifact.Verify.
func ValidateArtifact(target string, r io.Reader) error {
	if target == "linux-sh" {
		b := bufio.NewReader(r)
		start, _ := b.Peek(64)
		if len(start) == 0 || bytes.HasPrefix(start, []byte("version https://git-lfs.github.com/spec/")) {
			return errors.New("expected a shell script, not an empty file or Git LFS pointer")
		}
		for {
			ch, n, err := b.ReadRune()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if ch == 0 || ch == utf8.RuneError && n == 1 {
				return errors.New("linux-sh requires UTF-8 text without NUL")
			}
		}
	}
	// Only inspect a fixed size header. Never load untrusted offsets or
	// allocate sections based on untrusted lengths in an ELF file.
	class, machine := elf.ELFCLASS64, elf.EM_AARCH64
	size := 64
	switch target {
	case "linux-arm64":
	case "linux-armv7":
		class, machine, size = elf.ELFCLASS32, elf.EM_ARM, 52
	case "linux-amd64":
		machine = elf.EM_X86_64
	default:
		return errors.New("unknown plugin target")
	}
	var hdr [64]byte
	if _, err := io.ReadFull(r, hdr[:size]); err != nil {
		return errors.New("short plugin ELF header")
	}
	typ := elf.Type(binary.LittleEndian.Uint16(hdr[16:]))
	if string(hdr[:4]) != elf.ELFMAG || elf.Class(hdr[elf.EI_CLASS]) != class ||
		elf.Data(hdr[elf.EI_DATA]) != elf.ELFDATA2LSB || hdr[elf.EI_VERSION] != 1 ||
		(typ != elf.ET_EXEC && typ != elf.ET_DYN) || elf.Machine(binary.LittleEndian.Uint16(hdr[18:])) != machine {
		return errors.New("incompatible plugin ELF header")
	}
	return nil
}
