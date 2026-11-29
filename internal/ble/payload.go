package ble

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

var (
	debugMu sync.RWMutex
	debugFn func(string)
)

// SetDebugLogger registers (or clears with nil) a callback receiving raw BLE
// advertisement bytes and GATT packet traces.
func SetDebugLogger(fn func(string)) {
	debugMu.Lock()
	debugFn = fn
	debugMu.Unlock()
}

func debugLogf(format string, args ...any) {
	debugMu.RLock()
	fn := debugFn
	debugMu.RUnlock()
	if fn != nil {
		fn(fmt.Sprintf(format, args...))
	}
}

const (
	// FastInitUUID is the Google/Samsung Nearby FastInit BLE service UUID (0xFE2C).
	FastInitUUID = "0000fe2c-0000-1000-8000-00805f9b34fb"
	// QuickShareUUID is the Nearby Connections / Quick Share BLE service UUID (0xFEF3).
	QuickShareUUID = "0000fef3-0000-1000-8000-00805f9b34fb"
	// Slot0CharUUID is the Nearby Connections GATT advertisement slot-0 characteristic.
	Slot0CharUUID = "00000000-0000-3000-8000-000000000000"
	// WeaveToPeripheralUUID receives fragmented Weave GATT writes (phone -> PC).
	WeaveToPeripheralUUID = "00000100-0004-1000-8000-001a11000101"
	// WeaveFromPeripheralUUID sends fragmented Weave GATT notifications (PC -> phone).
	WeaveFromPeripheralUUID = "00000100-0004-1000-8000-001a11000102"
)

var (
	// 3-byte SHA-256 prefix of "NearbySharing" (matches mDNS _FC9F5ED42C8A type).
	quickShareSvcHash = [3]byte{0xfc, 0x9f, 0x5e}
	// Static header bytes of Nearby Share FastInit beacon:
	// version/flags/service prefix matching Android/Samsung Nearby FastInit triggers.
	fastInitPrefix = [14]byte{
		0xfc, 0x12, 0x8e, 0x01, 0x42,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
)

// QuickShareServiceIDHash returns the 3-byte NearbySharing service ID hash (fc 9f 5e).
func QuickShareServiceIDHash() [3]byte {
	return quickShareSvcHash
}

// FastInitPayload builds the 24-byte 0xFE2C service data used to wake nearby
// Samsung/Android Quick Share receivers so they begin advertising over mDNS.
func FastInitPayload() []byte {
	out := make([]byte, 24)
	copy(out[:14], fastInitPrefix[:])
	if _, err := rand.Read(out[14:]); err != nil {
		copy(out[14:], []byte{0xbf, 0x2d, 0x5b, 0xa0, 0xe1, 0xd8, 0x75, 0x24, 0xca, 0x00})
	}
	return out
}

// ReceiverServiceData builds the 0xFEF3 Nearby Connections BLE advertisement payload
// mirroring the mDNS TXT "n=" EndpointInfo so phones merge BLE and mDNS targets and
// connect back over Wi-Fi LAN TCP (all-zero BR/EDR MAC, no fake L2CAP PSM).
func ReceiverServiceData(endpointID string, info *protocol.EndpointInfo) ([]byte, error) {
	return ReceiverServiceDataWithMAC(endpointID, info, [6]byte{})
}

// ReceiverServiceDataWithMAC builds the 0xFEF3 Nearby Connections BLE advertisement payload
// embedding btMAC (big-endian BR/EDR MAC) when non-zero so peers can also connect over RFCOMM.
func ReceiverServiceDataWithMAC(endpointID string, info *protocol.EndpointInfo, btMAC [6]byte) ([]byte, error) {
	return ReceiverServiceDataWithPSM(endpointID, info, btMAC, 0)
}

// ReceiverServiceDataWithPSM builds the 0xFEF3 Nearby Connections BLE advertisement payload
// embedding btMAC (for Classic RFCOMM) and psm when non-zero (for BLE L2CAP CoC).
func ReceiverServiceDataWithPSM(endpointID string, info *protocol.EndpointInfo, btMAC [6]byte, psm uint16) ([]byte, error) {
	if len(endpointID) != 4 {
		endpointID = "QS00"
	}
	if info == nil {
		return nil, fmt.Errorf("nil endpoint info")
	}
	einfo, err := info.Marshal()
	if err != nil {
		return nil, err
	}
	if len(einfo) > 255 && info.Visible && len(info.Name) > 0 {
		// Clamp Name so the 1-byte length prefix in the BLE inner frame never overflows.
		excess := len(einfo) - 255
		trimmed := *info
		nameBytes := []byte(trimmed.Name)
		if excess < len(nameBytes) {
			trimmed.Name = string(nameBytes[:len(nameBytes)-excess])
		} else {
			trimmed.Name = ""
		}
		einfo, err = trimmed.Marshal()
		if err != nil {
			return nil, err
		}
	}
	if len(einfo) > 255 {
		return nil, fmt.Errorf("endpoint info length %d exceeds 255 bytes", len(einfo))
	}

	// Inner Nearby Connections offline BLE frame:
	//   [0x23] [fc 9f 5e] [endpoint_id(4)] [len(einfo)(1)] [einfo] [bt_mac(6)] [extra(2 zeros)]
	data := make([]byte, 0, 1+3+4+1+len(einfo)+8)
	data = append(data, protocol.PCP)
	data = append(data, quickShareSvcHash[:]...)
	data = append(data, endpointID[0], endpointID[1], endpointID[2], endpointID[3])
	data = append(data, byte(len(einfo)))
	data = append(data, einfo...)
	data = append(data, btMAC[:]...)
	data = append(data, 0x00, 0x00)

	var token [2]byte
	if _, err := rand.Read(token[:]); err != nil {
		token = [2]byte{0x42, 0x24}
	}

	// Mediums BLE advertisement wrapper:
	//   [0x48] [fc 9f 5e] [uint32 BE len(data)] [data] [token(2)] [extra_fields...]
	sd := make([]byte, 0, 1+3+4+len(data)+5)
	sd = append(sd, 0x48)
	sd = append(sd, quickShareSvcHash[:]...)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	sd = append(sd, lenBuf[:]...)
	sd = append(sd, data...)
	sd = append(sd, token[0], token[1])
	if psm > 0 {
		sd = append(sd, 0x01, byte(psm>>8), byte(psm))
	} else {
		sd = append(sd, 0x00)
	}
	return sd, nil
}

// murmur3X64Low matches Nearby's BloomFilter hash for NearbySharing service IDs.
func murmur3X64Low(data []byte) uint64 {
	const c1 uint64 = 0x87c37b91114253d5
	const c2 uint64 = 0x4cf5ad432745937f
	var h1, h2 uint64

	rotl := func(x uint64, r uint) uint64 { return (x << r) | (x >> (64 - r)) }
	fmix64 := func(k uint64) uint64 {
		k ^= k >> 33
		k *= 0xff51afd7ed558ccd
		k ^= k >> 33
		k *= 0xc4ceb9fe1a85ec53
		k ^= k >> 33
		return k
	}

	nblocks := len(data) / 16
	for i := 0; i < nblocks; i++ {
		b := data[i*16:]
		k1 := binary.LittleEndian.Uint64(b[:8])
		k2 := binary.LittleEndian.Uint64(b[8:16])

		k1 *= c1
		k1 = rotl(k1, 31)
		k1 *= c2
		h1 ^= k1
		h1 = rotl(h1, 27)
		h1 += h2
		h1 = h1*5 + 0x52dce729

		k2 *= c2
		k2 = rotl(k2, 33)
		k2 *= c1
		h2 ^= k2
		h2 = rotl(h2, 31)
		h2 += h1
		h2 = h2*5 + 0x38495ab5
	}

	t := data[nblocks*16:]
	var k1, k2 uint64
	switch len(t) {
	case 15:
		k2 ^= uint64(t[14]) << 48
		fallthrough
	case 14:
		k2 ^= uint64(t[13]) << 40
		fallthrough
	case 13:
		k2 ^= uint64(t[12]) << 32
		fallthrough
	case 12:
		k2 ^= uint64(t[11]) << 24
		fallthrough
	case 11:
		k2 ^= uint64(t[10]) << 16
		fallthrough
	case 10:
		k2 ^= uint64(t[9]) << 8
		fallthrough
	case 9:
		k2 ^= uint64(t[8])
		k2 *= c2
		k2 = rotl(k2, 33)
		k2 *= c1
		h2 ^= k2
		fallthrough
	case 8:
		k1 ^= uint64(t[7]) << 56
		fallthrough
	case 7:
		k1 ^= uint64(t[6]) << 48
		fallthrough
	case 6:
		k1 ^= uint64(t[5]) << 40
		fallthrough
	case 5:
		k1 ^= uint64(t[4]) << 32
		fallthrough
	case 4:
		k1 ^= uint64(t[3]) << 24
		fallthrough
	case 3:
		k1 ^= uint64(t[2]) << 16
		fallthrough
	case 2:
		k1 ^= uint64(t[1]) << 8
		fallthrough
	case 1:
		k1 ^= uint64(t[0])
		k1 *= c1
		k1 = rotl(k1, 31)
		k1 *= c2
		h1 ^= k1
	}

	l := uint64(len(data))
	h1 ^= l
	h2 ^= l
	h1 += h2
	h2 += h1
	h1 = fmix64(h1)
	h2 = fmix64(h2)
	h1 += h2
	return h1
}

// ReceiverHeader builds a legacy-sized (15-byte) Nearby Connections BLE v2
// advertisement header for 0xFEF3 containing the NearbySharing Bloom filter
// and a 4-byte dedup hash of fullAdvert.
func ReceiverHeader(fullAdvert []byte, extended bool) []byte {
	return ReceiverHeaderWithPSM(fullAdvert, extended, 0)
}

// ReceiverHeaderWithPSM builds a 15-byte (psm==0) or 17-byte (psm>0) Nearby Connections BLE v2
// advertisement header for 0xFEF3 containing the NearbySharing Bloom filter and optional L2CAP PSM.
func ReceiverHeaderWithPSM(fullAdvert []byte, extended bool, psm uint16) []byte {
	const nbits = 10 * 8
	var bloom [10]byte
	for _, pos := range nearbySharingBloomBits(nbits) {
		bloom[pos/8] |= 1 << uint(pos%8)
	}

	h := fnv.New32a()
	_, _ = h.Write(fullAdvert)
	var hashBuf [4]byte
	binary.BigEndian.PutUint32(hashBuf[:], h.Sum32())

	ver := byte((2 << 5) | 1)
	if extended {
		ver |= 0x10
	}
	capLen := 15
	if psm > 0 {
		capLen = 17
	}
	out := make([]byte, 0, capLen)
	out = append(out, ver)
	out = append(out, bloom[:]...)
	out = append(out, hashBuf[:]...)
	if psm > 0 {
		out = append(out, byte(psm>>8), byte(psm))
	}
	return out
}

func nearbySharingBloomBits(nbits int) []int {
	low := murmur3X64Low([]byte("NearbySharing"))
	hash1 := int32(uint32(low & 0xffffffff))
	hash2 := int32(uint32((low >> 32) & 0xffffffff))
	bits := make([]int, 0, 5)
	for i := int32(1); i <= 5; i++ {
		combined := hash1 + i*hash2
		if combined < 0 {
			combined = ^combined
		}
		bits = append(bits, int(uint32(combined))%nbits)
	}
	return bits
}

// MatchesHeaderBloom checks whether a 15- or 17-byte (or base64-encoded) BLE v2 0xFEF3 header advertises NearbySharing.
func MatchesHeaderBloom(hdr []byte) bool {
	_, ok := ParseHeaderPSM(hdr)
	return ok
}

// ParseHeaderPSM verifies a BLE v2 0xFEF3 header matches NearbySharing and extracts its optional L2CAP PSM.
func ParseHeaderPSM(hdr []byte) (psm uint16, matched bool) {
	raw := hdr
	if len(raw) != 15 && len(raw) != 17 {
		decoded, err := base64.StdEncoding.DecodeString(string(hdr))
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(string(hdr))
		}
		if err != nil || (len(decoded) != 15 && len(decoded) != 17) {
			return 0, false
		}
		raw = decoded
	}
	if (raw[0] >> 5) != 2 {
		return 0, false
	}
	bloom := raw[1:11]
	for _, pos := range nearbySharingBloomBits(10 * 8) {
		if bloom[pos/8]&(1<<uint(pos%8)) == 0 {
			return 0, false
		}
	}
	if len(raw) == 17 {
		psm = binary.BigEndian.Uint16(raw[15:17])
	}
	return psm, true
}

// ParsedAdvert holds the decoded contents of a Nearby Connections 0xFEF3 BLE advertisement.
type ParsedAdvert struct {
	EndpointID   string
	EndpointInfo *protocol.EndpointInfo
	BTAddr       [6]byte
	HasBTAddr    bool
	BLEPSM       uint16
}

// ParseReceiverServiceData decodes a full 0xFEF3 BLE advertisement (or Slot-0 GATT characteristic value).
func ParseReceiverServiceData(sd []byte) (*ParsedAdvert, error) {
	if len(sd) < 10 {
		return nil, fmt.Errorf("ble advertisement too short (%d bytes)", len(sd))
	}

	var inner []byte
	var extraFields []byte
	var isFast bool
	switch {
	case sd[0] == protocol.PCP && bytes.Equal(sd[1:4], quickShareSvcHash[:]):
		inner = sd
	case (sd[0]>>5) == 2 && (sd[0]&0x02) != 0 && len(sd) >= 12 && sd[2] == protocol.PCP:
		// Fast advertisement variant: [hdr(1)] [len(1)] [inner...] [token(2)] [extraFields...]
		isFast = true
		dataLen := int(sd[1])
		if dataLen <= 0 || 2+dataLen > len(sd) {
			return nil, fmt.Errorf("invalid fast BLE advertisement inner length %d", dataLen)
		}
		inner = sd[2 : 2+dataLen]
		if 2+dataLen+2 < len(sd) {
			extraFields = sd[2+dataLen+2:]
		}
	case (sd[0]>>5) == 2 && len(sd) >= 12 && bytes.Equal(sd[1:4], quickShareSvcHash[:]):
		dataLen := int(binary.BigEndian.Uint32(sd[4:8]))
		if dataLen <= 0 || 8+dataLen > len(sd) {
			return nil, fmt.Errorf("invalid BLE advertisement inner length %d (total %d)", dataLen, len(sd))
		}
		inner = sd[8 : 8+dataLen]
		if 8+dataLen+2 < len(sd) {
			extraFields = sd[8+dataLen+2:]
		}
	default:
		return nil, errors.New("not a NearbySharing 0xFEF3 advertisement")
	}

	if len(inner) < 6 || inner[0] != protocol.PCP {
		return nil, errors.New("inner BLE frame missing NearbySharing PCP header")
	}
	// Fast BLE adverts (0x4a) omit the 3-byte service_id_hash and start EndpointID at offset 1,
	// while full 0x48 adverts include service_id_hash before EndpointID (offset 4).
	eidAt := 4
	if isFast && (len(inner) < 9 || !bytes.Equal(inner[1:4], quickShareSvcHash[:])) {
		eidAt = 1
	} else if len(inner) < 9 || !bytes.Equal(inner[1:4], quickShareSvcHash[:]) {
		return nil, errors.New("inner BLE frame missing NearbySharing service hash")
	}
	if len(inner) < eidAt+5 {
		return nil, fmt.Errorf("inner BLE frame too short (%d bytes)", len(inner))
	}
	endpointID := string(inner[eidAt : eidAt+4])
	infoLen := int(inner[eidAt+4])
	if eidAt+5+infoLen > len(inner) {
		return nil, fmt.Errorf("truncated endpoint info in BLE frame (%d > %d)", eidAt+5+infoLen, len(inner))
	}
	epInfo, err := protocol.ParseEndpointInfo(inner[eidAt+5 : eidAt+5+infoLen])
	if err != nil {
		return nil, err
	}

	res := &ParsedAdvert{
		EndpointID:   endpointID,
		EndpointInfo: epInfo,
	}
	rest := inner[eidAt+5+infoLen:]
	if len(rest) >= 6 {
		var mac [6]byte
		copy(mac[:], rest[:6])
		if mac != ([6]byte{}) {
			res.BTAddr = mac
			res.HasBTAddr = true
		}
	}
	if !isFast && len(extraFields) >= 3 && (extraFields[0]&0x01) != 0 {
		res.BLEPSM = binary.BigEndian.Uint16(extraFields[1:3])
	}
	return res, nil
}
