package main

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strconv"
)

// DeviceIDModel represents an HDHomeRun device model for emulation
type DeviceIDModel struct {
	ModelNumber  string
	FriendlyName string
	FirmwareName string
	TunerCount   int
}

// defaultFirmwareVersion is reported when device.firmware_version is unset.
// Apps compare it against SiliconDust's latest release and prompt for an
// upgrade when it is older, so keep it at the current HDFX-4K release.
// ponytail: hard-coded, bump on each firmware release; mirror the real
// HDHomeRun's discover.json if the bumps get tedious.
const defaultFirmwareVersion = "20261107"

// Supported HDHomeRun models for emulation
var SupportedModels = map[string]DeviceIDModel{
	"HDFX-4K": {
		ModelNumber:  "HDFX-4K",
		FriendlyName: "HDHomeRun FLEX 4K",
		// Matches a real HDFX-4K's discover.json.
		FirmwareName: "hdhomerun_dvr_atsc3",
		TunerCount:   4,
	},
	"HDHR3-US": {
		ModelNumber:  "HDHR3-US",
		FriendlyName: "HDHomeRun PRIME",
		FirmwareName: "hdhomerun3_cablecard",
		TunerCount:   3,
	},
	"HDHR4-2US": {
		ModelNumber:  "HDHR4-2US",
		FriendlyName: "HDHomeRun FLEX",
		FirmwareName: "hdhomerun4_atsc",
		TunerCount:   2,
	},
	"HDHOMERUN3": {
		ModelNumber:  "HDHOMERUN3",
		FriendlyName: "HDHomeRun",
		FirmwareName: "hdhomerun3_dvbt",
		TunerCount:   2,
	},
}

// deviceIDChecksumTable is the nibble lookup table from libhdhomerun's
// hdhomerun_discover_validate_device_id.
var deviceIDChecksumTable = [16]uint32{0xA, 0x5, 0xF, 0x6, 0x7, 0xC, 0x1, 0xB, 0x9, 0x2, 0x8, 0xD, 0x4, 0x3, 0xE, 0x0}

// deviceIDChecksum XORs the ID's nibbles, passing every other one (starting
// with the most significant) through the lookup table. A valid ID gives 0.
func deviceIDChecksum(id uint32) uint32 {
	var sum uint32
	for shift := 28; shift >= 0; shift -= 8 {
		sum ^= deviceIDChecksumTable[(id>>shift)&0xF]
		sum ^= (id >> (shift - 4)) & 0xF
	}
	return sum
}

// ValidateDeviceID reports whether id is an 8-hex-digit HDHomeRun device ID
// with a valid checksum. libhdhomerun-based clients ignore devices whose ID
// fails it.
func ValidateDeviceID(id string) bool {
	if len(id) != 8 {
		return false
	}
	v, err := strconv.ParseUint(id, 16, 32)
	return err == nil && deviceIDChecksum(uint32(v)) == 0
}

// NewDeviceID returns a random, checksum-valid device ID. Like real devices
// it starts with 1; the last nibble is chosen to make the checksum 0.
func NewDeviceID() string {
	var b [4]byte
	rand.Read(b[:]) //nolint:errcheck // crypto/rand.Read never fails
	id := 0x10000000 | binary.BigEndian.Uint32(b[:])&0x00FFFFF0
	return fmt.Sprintf("%08X", id|deviceIDChecksum(id))
}

// GetModelInfo returns the DeviceIDModel for a given model type
func GetModelInfo(modelType string) (DeviceIDModel, error) {
	model, ok := SupportedModels[modelType]
	if !ok {
		return DeviceIDModel{}, fmt.Errorf("unknown model type: %s", modelType)
	}
	return model, nil
}
