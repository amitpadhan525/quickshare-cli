package protocol

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// ServiceType is the mDNS service type for Google Nearby Share / Quick Share.
	ServiceType = "_FC9F5ED42C8A._tcp"

	// PCP is the Peer-to-Peer Cluster Protocol prefix byte used in mDNS instance names.
	PCP byte = 0x23

	// minEndpointInfoLen is 1 header byte + 16 salt/metadata-key bytes.
	minEndpointInfoLen = 17
)

// ServiceIDHash is the 3-byte prefix of SHA256("NearbySharing").
var ServiceIDHash = [3]byte{0xFC, 0x9F, 0x5E}

// DeviceType identifies the remote or local device category in EndpointInfo.
type DeviceType uint8

const (
	DeviceUnknown  DeviceType = 0
	DevicePhone    DeviceType = 1
	DeviceTablet   DeviceType = 2
	DeviceLaptop   DeviceType = 3
	DeviceCar      DeviceType = 4
	DeviceFoldable DeviceType = 5
	DeviceXR       DeviceType = 6
)

func (d DeviceType) String() string {
	switch d {
	case DevicePhone:
		return "Phone"
	case DeviceTablet:
		return "Tablet"
	case DeviceLaptop:
		return "Laptop"
	case DeviceCar:
		return "Car"
	case DeviceFoldable:
		return "Foldable"
	case DeviceXR:
		return "XR"
	default:
		return "Unknown"
	}
}

// ParseDeviceType converts a CLI string into a DeviceType.
func ParseDeviceType(s string) (DeviceType, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "laptop", "pc", "computer", "desktop":
		return DeviceLaptop, nil
	case "phone", "mobile":
		return DevicePhone, nil
	case "tablet":
		return DeviceTablet, nil
	case "unknown":
		return DeviceUnknown, nil
	default:
		return DeviceUnknown, fmt.Errorf("unsupported device type %q (use laptop, phone, or tablet)", s)
	}
}

// EndpointInfo encodes Quick Share mDNS TXT ("n=") and ConnectionRequest endpoint metadata.
type EndpointInfo struct {
	Name       string
	DeviceType DeviceType
	Visible    bool
	QRCodeData []byte
	VendorID   *byte
}

// GenerateEndpointID returns a random 4-character alphanumeric endpoint ID.
func GenerateEndpointID() (string, error) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate endpoint id: %w", err)
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf), nil
}

// BuildServiceInstanceName encodes the 10-byte Quick Share mDNS service instance name.
func BuildServiceInstanceName(endpointID string) (string, error) {
	if len(endpointID) != 4 {
		return "", fmt.Errorf("endpoint ID must be 4 bytes, got %d", len(endpointID))
	}
	raw := []byte{
		PCP,
		endpointID[0], endpointID[1], endpointID[2], endpointID[3],
		ServiceIDHash[0], ServiceIDHash[1], ServiceIDHash[2],
		0x00, 0x00,
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ParseServiceInstanceName validates and extracts the 4-character endpoint ID from an mDNS instance name.
func ParseServiceInstanceName(instanceName string) (string, bool) {
	decoded, err := decodeURLSafeBase64(instanceName)
	if err != nil || len(decoded) < 10 {
		return "", false
	}
	if decoded[0] != PCP {
		return "", false
	}
	if decoded[5] != ServiceIDHash[0] || decoded[6] != ServiceIDHash[1] || decoded[7] != ServiceIDHash[2] {
		return "", false
	}
	return string(decoded[1:5]), true
}

var processIdentity [16]byte

func init() {
	_, _ = rand.Read(processIdentity[:])
}

// Marshal serializes EndpointInfo into its binary wire format.
func (e *EndpointInfo) Marshal() ([]byte, error) {
	var firstByte byte
	if !e.Visible {
		firstByte |= 0x10
	}
	firstByte |= (byte(e.DeviceType) & 0x07) << 1

	out := make([]byte, 0, 18+len(e.Name)+len(e.QRCodeData)+4)
	out = append(out, firstByte)
	out = append(out, processIdentity[:]...)

	if e.Visible {
		nameBytes := truncateUTF8(e.Name, 255)
		out = append(out, byte(len(nameBytes)))
		out = append(out, nameBytes...)
	}

	if len(e.QRCodeData) > 0 {
		if len(e.QRCodeData) > 255 {
			return nil, errors.New("QR code TLV data exceeds 255 bytes")
		}
		out = append(out, 1, byte(len(e.QRCodeData)))
		out = append(out, e.QRCodeData...)
	}
	if e.VendorID != nil {
		out = append(out, 2, 1, *e.VendorID)
	}
	return out, nil
}

// EncodeTXT encodes EndpointInfo for the mDNS TXT "n" record.
func (e *EndpointInfo) EncodeTXT() (string, error) {
	raw, err := e.Marshal()
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ParseEndpointInfo decodes binary EndpointInfo from a ConnectionRequest or mDNS TXT record.
func ParseEndpointInfo(data []byte) (*EndpointInfo, error) {
	if len(data) < minEndpointInfoLen {
		return nil, fmt.Errorf("endpoint info too short: %d bytes", len(data))
	}
	visible := (data[0] & 0x10) == 0
	devType := DeviceType((data[0] & 0x0E) >> 1)

	info := &EndpointInfo{
		DeviceType: devType,
		Visible:    visible,
	}

	offset := minEndpointInfoLen
	if len(data) == minEndpointInfoLen {
		// Samsung/Android endpoints can emit a bare 17-byte header without an
		// embedded display name (see rquickshare#431); accept cleanly.
		info.Visible = false
		return info, nil
	}
	if visible {
		if len(data) < offset+1 {
			return nil, errors.New("endpoint info truncated before name length")
		}
		nameLen := int(data[offset])
		offset++
		if len(data) < offset+nameLen {
			return nil, errors.New("endpoint info truncated inside name")
		}
		nameBytes := data[offset : offset+nameLen]
		if !utf8.Valid(nameBytes) {
			return nil, errors.New("endpoint device name is not valid UTF-8")
		}
		info.Name = string(nameBytes)
		offset += nameLen
	}

	for offset+2 <= len(data) {
		tlvType := data[offset]
		tlvLen := int(data[offset+1])
		offset += 2
		if offset+tlvLen > len(data) {
			break
		}
		val := data[offset : offset+tlvLen]
		switch tlvType {
		case 1:
			cp := make([]byte, len(val))
			copy(cp, val)
			info.QRCodeData = cp
		case 2:
			if len(val) == 1 {
				v := val[0]
				info.VendorID = &v
			}
		}
		offset += tlvLen
	}

	return info, nil
}

// DecodeEndpointInfoTXT decodes a base64url-encoded "n" TXT record value.
func DecodeEndpointInfoTXT(encoded string) (*EndpointInfo, error) {
	raw, err := decodeURLSafeBase64(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode endpoint info base64: %w", err)
	}
	return ParseEndpointInfo(raw)
}

func decodeURLSafeBase64(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	s = strings.ReplaceAll(s, "+", "-")
	s = strings.ReplaceAll(s, "/", "_")
	return base64.RawURLEncoding.DecodeString(s)
}

func truncateUTF8(s string, maxBytes int) []byte {
	b := []byte(s)
	if len(b) <= maxBytes {
		return b
	}
	b = b[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}
