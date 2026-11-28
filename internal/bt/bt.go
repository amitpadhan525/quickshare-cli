package bt

import (
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// NearbySharingUUIDBytes returns the 16-byte UUID v3 derived from "NearbySharing"
// (matching Java UUID.nameUUIDFromBytes("NearbySharing")).
func NearbySharingUUIDBytes() [16]byte {
	sum := md5.Sum([]byte("NearbySharing"))
	sum[6] = (sum[6] & 0x0f) | 0x30
	sum[8] = (sum[8] & 0x3f) | 0x80
	return sum
}

// NearbySharingUUID returns the canonical dashed UUID string for NearbySharing RFCOMM SDP.
func NearbySharingUUID() string {
	u := NearbySharingUUIDBytes()
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// FormatMAC formats a 6-byte big-endian MAC address as AA:BB:CC:DD:EE:FF.
func FormatMAC(mac [6]byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X",
		mac[0], mac[1], mac[2], mac[3], mac[4], mac[5])
}

// ParseMAC parses a colon-separated MAC address into big-endian bytes.
func ParseMAC(s string) ([6]byte, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 6 {
		return [6]byte{}, fmt.Errorf("invalid MAC address %q", s)
	}
	var out [6]byte
	for i, p := range parts {
		b, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return [6]byte{}, fmt.Errorf("invalid MAC address %q: %w", s, err)
		}
		out[i] = byte(b)
	}
	return out, nil
}

func reverseMAC(be [6]byte) [6]byte {
	return [6]byte{be[5], be[4], be[3], be[2], be[1], be[0]}
}

func buildSDPServiceSearchAttrReq(txID uint16, uuid16 [16]byte, cont []byte) []byte {
	// ServiceSearchPattern: DES sequence (0x35, len=17) -> UUID128 (0x1c) + 16 bytes
	var params []byte
	params = append(params, 0x35, 17, 0x1c)
	params = append(params, uuid16[:]...)

	// MaximumAttributeByteCount
	var maxBytes [2]byte
	binary.BigEndian.PutUint16(maxBytes[:], 0xFFFF)
	params = append(params, maxBytes[:]...)

	// AttributeIDList: DES sequence (0x35, len=5) -> uint32 range 0x0000..0xFFFF (0x0a + 4 bytes)
	params = append(params, 0x35, 5, 0x0a, 0x00, 0x00, 0xff, 0xff)

	// ContinuationState
	if len(cont) > 16 {
		cont = cont[:16]
	}
	params = append(params, byte(len(cont)))
	params = append(params, cont...)

	out := make([]byte, 5+len(params))
	out[0] = 0x06 // SDP_ServiceSearchAttributeRequest
	binary.BigEndian.PutUint16(out[1:3], txID)
	binary.BigEndian.PutUint16(out[3:5], uint16(len(params)))
	copy(out[5:], params)
	return out
}

func parseSDPServiceSearchAttrResp(pkt []byte) (attrBytes []byte, cont []byte, err error) {
	if len(pkt) < 7 {
		return nil, nil, fmt.Errorf("SDP packet too short (%d bytes)", len(pkt))
	}
	if pkt[0] == 0x01 {
		return nil, nil, errors.New("SDP error response")
	}
	if pkt[0] != 0x07 {
		return nil, nil, fmt.Errorf("unexpected SDP PDU 0x%02x", pkt[0])
	}
	paramLen := int(binary.BigEndian.Uint16(pkt[3:5]))
	if 5+paramLen > len(pkt) || paramLen < 3 {
		return nil, nil, errors.New("truncated SDP response")
	}
	params := pkt[5 : 5+paramLen]
	attrByteCount := int(binary.BigEndian.Uint16(params[0:2]))
	if 2+attrByteCount+1 > len(params) {
		return nil, nil, errors.New("truncated SDP attribute list")
	}
	attrBytes = params[2 : 2+attrByteCount]
	contLen := int(params[2+attrByteCount])
	if 2+attrByteCount+1+contLen > len(params) {
		return nil, nil, errors.New("truncated SDP continuation state")
	}
	if contLen > 0 {
		cont = append([]byte(nil), params[2+attrByteCount+1:2+attrByteCount+1+contLen]...)
	}
	return attrBytes, cont, nil
}

type sdpElem struct {
	typ  uint8
	data []byte
}

func readSDPElem(b []byte) (sdpElem, int, error) {
	if len(b) < 1 {
		return sdpElem{}, 0, errors.New("empty SDP element")
	}
	hdr := b[0]
	typ := hdr >> 3
	szDesc := hdr & 0x07
	if typ == 0 {
		return sdpElem{typ: 0}, 1, nil
	}
	var dataLen int
	var off int
	switch szDesc {
	case 0:
		dataLen, off = 1, 1
	case 1:
		dataLen, off = 2, 1
	case 2:
		dataLen, off = 4, 1
	case 3:
		dataLen, off = 8, 1
	case 4:
		dataLen, off = 16, 1
	case 5:
		if len(b) < 2 {
			return sdpElem{}, 0, errors.New("truncated SDP len8")
		}
		dataLen, off = int(b[1]), 2
	case 6:
		if len(b) < 3 {
			return sdpElem{}, 0, errors.New("truncated SDP len16")
		}
		dataLen, off = int(binary.BigEndian.Uint16(b[1:3])), 3
	case 7:
		if len(b) < 5 {
			return sdpElem{}, 0, errors.New("truncated SDP len32")
		}
		dataLen, off = int(binary.BigEndian.Uint32(b[1:5])), 5
	}
	if off+dataLen > len(b) {
		return sdpElem{}, 0, errors.New("truncated SDP element payload")
	}
	return sdpElem{typ: typ, data: b[off : off+dataLen]}, off + dataLen, nil
}

// extractRFCOMMChannel walks an SDP AttributeLists DES payload to find ProtocolDescriptorList (0x0004)
// and extract the RFCOMM channel (protocol UUID 0x0003).
func extractRFCOMMChannel(attrLists []byte) (uint8, error) {
	outer, _, err := readSDPElem(attrLists)
	if err != nil || outer.typ != 6 {
		return 0, errors.New("expected outer DES sequence in SDP attributes")
	}
	pos := 0
	for pos < len(outer.data) {
		rec, n, err := readSDPElem(outer.data[pos:])
		if err != nil {
			break
		}
		pos += n
		if rec.typ != 6 {
			continue
		}
		if ch, ok := findRFCOMMInRecord(rec.data); ok {
			return ch, nil
		}
	}
	return 0, errors.New("RFCOMM channel not found in SDP response")
}

func findRFCOMMInRecord(rec []byte) (uint8, bool) {
	pos := 0
	for pos < len(rec) {
		idElem, n1, err := readSDPElem(rec[pos:])
		if err != nil {
			return 0, false
		}
		pos += n1
		valElem, n2, err := readSDPElem(rec[pos:])
		if err != nil {
			return 0, false
		}
		pos += n2
		if idElem.typ == 1 && len(idElem.data) == 2 && binary.BigEndian.Uint16(idElem.data) == 0x0004 && valElem.typ == 6 {
			if ch, ok := findRFCOMMInProtoList(valElem.data); ok {
				return ch, true
			}
		}
	}
	return 0, false
}

func findRFCOMMInProtoList(list []byte) (uint8, bool) {
	pos := 0
	for pos < len(list) {
		protoDesc, n, err := readSDPElem(list[pos:])
		if err != nil {
			return 0, false
		}
		pos += n
		if protoDesc.typ != 6 {
			continue
		}
		p := 0
		isRFCOMM := false
		for p < len(protoDesc.data) {
			el, m, err := readSDPElem(protoDesc.data[p:])
			if err != nil {
				break
			}
			p += m
			if el.typ == 3 && len(el.data) == 2 && binary.BigEndian.Uint16(el.data) == 0x0003 {
				isRFCOMM = true
				continue
			}
			if isRFCOMM && el.typ == 1 && len(el.data) == 1 && el.data[0] >= 1 && el.data[0] <= 30 {
				return el.data[0], true
			}
		}
	}
	return 0, false
}
