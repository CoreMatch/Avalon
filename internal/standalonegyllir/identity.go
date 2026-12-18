package standalonegyllir

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/CoreMatch/Avalon/internal/util/javautf"
)

const identityPrefix = "A2F7D94C"

func (a *Admission) effectiveID(profile string) string {
	mac := hmac.New(sha256.New, a.key[:])
	mac.Write([]byte("armorial-rw-player-v1\x00" + a.config.Issuer + "\x00" + a.config.Deployment + "\x00" + profile))
	return identityPrefix + strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))[len(identityPrefix):]
}

// Registration replaces only the name and native digest on a verified socket.
func Registration(body []byte, identity *Identity) ([]byte, error) {
	_, versionAt, err := readUTF(body, 0)
	if err != nil {
		return nil, err
	}
	nameAt := versionAt + 12
	_, nameEnd, err := readUTF(body, nameAt)
	if err != nil || nameEnd >= len(body) {
		return nil, errRegistration
	}

	clientAt := nameEnd + 1
	if body[nameEnd] != 0 {
		_, clientAt, err = readUTF(body, clientAt)
		if err != nil {
			return nil, err
		}
	}
	_, idAt, err := readUTF(body, clientAt)
	if err != nil {
		return nil, err
	}
	nativeID, idEnd, err := readUTF(body, idAt)
	if err != nil {
		return nil, err
	}
	if identity == nil {
		if len(nativeID) >= len(identityPrefix) && strings.EqualFold(nativeID[:len(identityPrefix)], identityPrefix) {
			return nil, errRegistration
		}
		return body, nil
	}
	if _, err := hex.DecodeString(nativeID); err != nil || len(nativeID) != 64 {
		return nil, errRegistration
	}

	result := append([]byte(nil), body[:nameAt]...)
	result = appendUTF(result, identity.Name)
	result = append(result, body[nameEnd:idAt]...)
	result = appendUTF(result, identity.ID)
	return append(result, body[idEnd:]...), nil
}

var errRegistration = errors.New("invalid RW registration identity")

func readUTF(body []byte, start int) (string, int, error) {
	if start+2 > len(body) {
		return "", 0, errRegistration
	}
	end := start + 2 + int(binary.BigEndian.Uint16(body[start:]))
	if end > len(body) {
		return "", 0, errRegistration
	}
	value, err := javautf.Decode(body[start+2 : end])
	return value, end, err
}

func appendUTF(dst []byte, value string) []byte {
	encoded := javautf.Encode(value)
	return append(binary.BigEndian.AppendUint16(dst, uint16(len(encoded))), encoded...)
}
