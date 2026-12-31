package model

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// Log IDs are private even in pagination tokens. Use a separate derived key
// and authenticate the normalized query (Cursor cleared) plus current scope.
func statsCursorCipher() (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(common.SessionSecret), nil, "new-api:stats-cursor:v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func signStatsCursor(access StatsAccess, query any, position any) (string, error) {
	aead, err := statsCursorCipher()
	if err != nil {
		return "", err
	}
	binding, err := common.Marshal([]any{access, query})
	if err != nil {
		return "", err
	}
	data, err := common.Marshal(position)
	if err != nil {
		return "", err
	}
	expires := time.Now().Add(10 * time.Minute).Unix()
	payload := binary.BigEndian.AppendUint64(nil, uint64(expires))
	sealed := aead.Seal(nil, nil, append(payload, data...), binding)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func readStatsCursor(cursor string, access StatsAccess, query any, position any) error {
	if len(cursor) > 4096 {
		return ErrStatsCursor
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return ErrStatsCursor
	}
	aead, err := statsCursorCipher()
	if err != nil {
		return err
	}
	binding, err := common.Marshal([]any{access, query})
	if err != nil {
		return err
	}
	data, err := aead.Open(nil, nil, sealed, binding)
	if err != nil || len(data) <= 8 || int64(binary.BigEndian.Uint64(data)) <= time.Now().Unix() {
		return ErrStatsCursor
	}
	if common.Unmarshal(data[8:], position) != nil {
		return ErrStatsCursor
	}
	return nil
}
