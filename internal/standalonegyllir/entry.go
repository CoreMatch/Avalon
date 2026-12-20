package standalonegyllir

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

const (
	gameVersion               = 176
	CapabilityInvitationState = "session_invitation_state_v1"
	capabilityTokenPattern    = `^[a-z0-9][a-z0-9_-]{0,31}$`
	opaquePattern             = `^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$`
)

var (
	capabilityPattern = regexp.MustCompile(capabilityTokenPattern)
	opaquePatternRE   = regexp.MustCompile(opaquePattern)
)

// QueryResult is the parsed native preregistration query. Forward carries any
// trusted route selector that remains after stripping the extension prefix and
// the one-use Normal selection reference.
type QueryResult struct {
	Capabilities []string
	Invitation   bool
	Selection    string
	Forward      string
}

// ParsePreregisterQuery parses and removes the reserved ~ext~ capability
// prefix and an optional ~sel~ Normal selection route selector.
func ParsePreregisterQuery(query string) (QueryResult, error) {
	var out QueryResult
	rest := query
	if strings.HasPrefix(rest, "~ext~") {
		rest = strings.TrimPrefix(rest, "~ext~")
		var ext string
		if idx := strings.IndexByte(rest, ' '); idx >= 0 {
			ext, rest = rest[:idx], rest[idx+1:]
		} else {
			ext, rest = rest, ""
		}
		if ext == "" {
			return out, errors.New("invalid extension capability prefix")
		}
		for _, token := range strings.Split(ext, ",") {
			if !capabilityPattern.MatchString(token) {
				return out, errors.New("invalid extension capability token")
			}
			out.Capabilities = append(out.Capabilities, token)
			if token == CapabilityInvitationState {
				out.Invitation = true
			}
		}
	}
	if strings.HasPrefix(rest, "~sel~") {
		selection := strings.TrimPrefix(rest, "~sel~")
		if !opaquePatternRE.MatchString(selection) {
			return out, errors.New("invalid selection reference")
		}
		out.Selection = selection
		rest = ""
	}
	out.Forward = rest
	return out, nil
}

// BindSelection consumes a Normal-mode one-use selection at this entry and
// verifies it belongs to the currently published exact room generation.
func (a *Admission) BindSelection(ctx context.Context, selection string) error {
	if !opaquePatternRE.MatchString(selection) {
		return socketDecision("rw_selection_invalid")
	}
	raw, ok := a.api.(*api)
	if !ok || raw == nil {
		return unavailable
	}
	bindAPI := raw.scoped("rw_selection_bind")
	if bindAPI == nil {
		return unavailable
	}
	destination, generation := a.currentDestinationIdentity()
	if destination == "" || generation == "" {
		return socketDecision("rw_selection_invalid")
	}
	body := selectionBindBody{
		RequestID:   newRequestID(),
		Selection:   selection,
		Host:        a.config.Host,
		Port:        a.config.Port,
		Mode:        "normal",
		Correlation: newOpaque(),
	}
	result, err := raw.bindSelection(ctx, bindAPI, body)
	if err != nil {
		return err
	}
	if result.Destination != destination || result.Generation != generation ||
		result.Host != a.config.Host || result.Port != a.config.Port ||
		result.Mode != "normal" || result.Build != gameVersion || result.TransportRevision != 2 {
		return socketDecision("rw_selection_invalid")
	}
	return nil
}

func newOpaque() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

type helloVersionError struct {
	version int
}

func (e *helloVersionError) Error() string { return "unsupported game hello version" }

type destinationHello struct {
	Version           int
	Host              string
	Port              int
	PublicEntry       string
	Selection         string
	TransferReference string
	PreviousAttemptID string
}

// DecodeStrictObject parses exactly one JSON object without duplicate keys or
// trailing data.
func decodeStrictObject(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("invalid object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("invalid key")
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, errors.New("duplicate key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	token, err = dec.Token()
	if err != nil || token != json.Delim('}') {
		return nil, errors.New("invalid object end")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return fields, nil
}

func readString(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func readInt(fields map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := fields[key]
	if !ok {
		return 0, false
	}
	var value int
	if json.Unmarshal(raw, &value) != nil {
		return 0, false
	}
	return value, true
}

func readHello(r io.Reader) (int, selection, destinationHello, error) {
	var lengthBytes [4]byte
	if _, err := io.ReadFull(r, lengthBytes[:]); err != nil {
		return 0, selection{}, destinationHello{}, err
	}
	size := int(lengthBytes[0])<<24 | int(lengthBytes[1])<<16 | int(lengthBytes[2])<<8 | int(lengthBytes[3])
	if size == 0 || size > 4096 {
		return 0, selection{}, destinationHello{}, errors.New("invalid game control length")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, selection{}, destinationHello{}, err
	}
	fields, err := decodeStrictObject(body)
	if err != nil {
		return 0, selection{}, destinationHello{}, err
	}
	version, ok := readInt(fields, "v")
	if !ok {
		return 0, selection{}, destinationHello{}, errors.New("invalid game hello version")
	}
	kind, ok := readString(fields, "type")
	if !ok || kind != "hello" {
		return version, selection{}, destinationHello{}, errors.New("invalid game hello type")
	}
	switch version {
	case 2:
		if len(fields) != 5 {
			return version, selection{}, destinationHello{}, errors.New("invalid game hello fields")
		}
		lobby, okLobby := readString(fields, "lobby_id")
		host, okHost := readString(fields, "host")
		port, okPort := readInt(fields, "port")
		if !okLobby || !okHost || !okPort {
			return version, selection{}, destinationHello{}, errors.New("invalid game hello fields")
		}
		return version, selection{Version: 2, Type: "hello", Lobby: lobby, Host: host, Port: port}, destinationHello{}, nil
	case 3:
		for key := range fields {
			switch key {
			case "v", "type", "host", "port", "public_entry_id", "selection", "transfer_reference", "previous_attempt_id":
			default:
				return version, selection{}, destinationHello{}, errors.New("invalid game hello field")
			}
		}
		host, okHost := readString(fields, "host")
		port, okPort := readInt(fields, "port")
		entry, okEntry := readString(fields, "public_entry_id")
		if !okHost || !okPort || !okEntry {
			return version, selection{}, destinationHello{}, errors.New("invalid game hello fields")
		}
		hello := destinationHello{Version: 3, Host: host, Port: port, PublicEntry: entry}
		_, hasSelection := fields["selection"]
		_, hasTransfer := fields["transfer_reference"]
		_, hasPrevious := fields["previous_attempt_id"]
		if hasSelection == hasTransfer || (hasSelection && hasPrevious) ||
			(hasTransfer != hasPrevious) {
			return version, selection{}, destinationHello{}, errors.New("invalid game hello authorization")
		}
		if hasSelection {
			selectionValue, ok := readString(fields, "selection")
			if !ok || !opaquePatternRE.MatchString(selectionValue) {
				return version, selection{}, destinationHello{}, errors.New("invalid game hello selection")
			}
			hello.Selection = selectionValue
		} else {
			transfer, okTransfer := readString(fields, "transfer_reference")
			previous, okPrevious := readString(fields, "previous_attempt_id")
			if !okTransfer || !okPrevious || !opaquePatternRE.MatchString(transfer) || !opaquePatternRE.MatchString(previous) {
				return version, selection{}, destinationHello{}, errors.New("invalid game hello transfer")
			}
			hello.TransferReference, hello.PreviousAttemptID = transfer, previous
		}
		return version, selection{}, hello, nil
	default:
		return version, selection{}, destinationHello{}, &helloVersionError{version: version}
	}
}
