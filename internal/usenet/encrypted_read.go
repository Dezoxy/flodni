package usenet

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"io"
	"math"
)

const archiveBlockMask = aes.BlockSize - 1

func packedMemberSize(size int64, crypt *archiveKey) int64 {
	if crypt != nil {
		return encryptedMemberSize(size)
	}
	return max(size, 0)
}

func encryptedMemberSize(size int64) int64 {
	if size <= 0 || size > math.MaxInt64-archiveBlockMask {
		return 0
	}
	return (size + archiveBlockMask) &^ archiveBlockMask
}

// decryptMemberBoundary uses only complete ciphertext blocks from a verified
// endpoint. At a nonzero offset its first complete block is the CBC input for
// the next one. Leave any missing bytes outside the verified proof.
func decryptMemberBoundary(crypt *archiveKey, b verifiedBoundary, size int64) (verifiedBoundary, error) {
	if crypt == nil || len(b.data) == 0 {
		return b, nil
	}
	start := (b.offset + archiveBlockMask) &^ archiveBlockMask
	end := (b.offset + int64(len(b.data))) &^ archiveBlockMask
	iv := crypt.iv
	if start != 0 {
		if end-start <= aes.BlockSize {
			return verifiedBoundary{}, nil
		}
		copy(iv[:], b.data[start-b.offset:start-b.offset+aes.BlockSize])
		start += aes.BlockSize
	}
	if start >= size || start >= end {
		return verifiedBoundary{}, nil
	}
	block, err := aes.NewCipher(crypt.key)
	if err != nil {
		return verifiedBoundary{}, ErrUnsupported
	}
	plain := make([]byte, end-start)
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(plain, b.data[start-b.offset:end-b.offset])
	return verifiedBoundary{offset: start, data: plain[:min(end, size)-start]}, nil
}

// Read the enclosing ciphertext blocks and at most one preceding block. A
// block can span any number of short volumes or articles. Only the requested
// plaintext is copied to p and the shared article cache remains immutable.
func (l *Library) readEncryptedAt(ctx context.Context, file *File, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off >= file.Size {
		return 0, io.EOF
	}
	if encryptedMemberSize(file.Size) == 0 {
		return 0, ErrUnsupported
	}
	block, err := aes.NewCipher(file.crypt.key)
	if err != nil {
		return 0, ErrUnsupported
	}
	end := off + min(int64(len(p)), file.Size-off)
	first := off &^ archiveBlockMask
	start := max(first-aes.BlockSize, 0)
	stop := (end + archiveBlockMask) &^ archiveBlockMask
	previous := file.crypt.iv
	var ciphertext, plaintext [aes.BlockSize]byte
	var filled, n int
	pos := start
	err = l.readFilePayload(ctx, file, start, stop-start, func(data []byte, _ payloadSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for len(data) > 0 {
			if pos%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			read := copy(ciphertext[filled:], data)
			filled += read
			data = data[read:]
			if filled != aes.BlockSize {
				continue
			}
			if pos >= first {
				block.Decrypt(plaintext[:], ciphertext[:])
				subtle.XORBytes(plaintext[:], plaintext[:], previous[:])
				n += copy(p[n:], plaintext[max(off-pos, 0):min(end-pos, aes.BlockSize)])
			}
			previous = ciphertext
			pos += aes.BlockSize
			filled = 0
		}
		return nil
	})
	if err != nil {
		return n, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
