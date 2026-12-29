package perfvardevice

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

const (
	// the device program's socket, set by the test that starts it
	SocketEnv = "PERFVAR_SDK_DEVICE_PROCESS"
	// A dial's bytes wait in the emulated link, not in the socket behind it:
	// the least that keeps a full segment moving.
	DialBufferByteCount = 16 * 1024
	// What the device sends waits in its own socket, where it sees it, and not on
	// the way to the emulated link: the least that keeps a fast line full.
	DialSendBufferByteCount = 4 * 1024
)

// Sources names the commits the program is built from, for the log of the test:
// the builder sets it with the linker's -X.
var Sources = "sources that its builder did not name"

// The first line of a connection: what it carries.
type Hello struct {
	Kind string `json:"kind"`
	// a dial's
	Network string `json:"network,omitempty"`
	Address string `json:"address,omitempty"`
}

const (
	KindControl = "control"
	KindPackets = "packets"
	KindDial    = "dial"
)

// The answer to a dial. Without an error, the socket that carries it follows (SendSocket).
type DialResult struct {
	Error         string `json:"error,omitempty"`
	LocalAddress  string `json:"local_address,omitempty"`
	RemoteAddress string `json:"remote_address,omitempty"`
}

type Config struct {
	ApiUrl      string `json:"api_url"`
	PlatformUrl string `json:"platform_url"`
	ByJwt       string `json:"by_jwt"`
	// DER, trusted for the platform and for the tunnel's resolver
	PlatformCertificate []byte `json:"platform_certificate"`
	ResolverCertificate []byte `json:"resolver_certificate"`
	// the quality providers first, then the speed ones
	ProviderIds  []string `json:"provider_ids"`
	QualityCount int      `json:"quality_count"`
	// the address of the page's files, on port 443
	PageOrigin   string   `json:"page_origin"`
	TunAddresses []string `json:"tun_addresses"`
	// as NewConsumerDevice takes it
	TransportMode string `json:"transport_mode"`
	// the device with the packet tunnel's Go limit and policy; else as in the
	// test's own process, with no limit
	IosMemory bool `json:"ios_memory"`
	// the device has one exit, through the one provider it is given, so that
	// everything it carries shares that exit (oneExitDiscovery)
	OneExit bool `json:"one_exit"`
	// as SetPostQuantumEncryption takes it
	PostQuantumEncryption *bool `json:"post_quantum_encryption"`
}

// What a run's times depend on, as the device has it.
type Phone struct {
	TransportMode string `json:"transport_mode"`
	ExitCount     int    `json:"exit_count"`
	// the post-quantum encryption, on or off
	Encryption string `json:"encryption"`
}

// What the device's process answers: once when its window is full, once for
// each page, and once when its device has closed.
type Report struct {
	Error string `json:"error,omitempty"`
	// what the program is built from (Sources)
	Sources string `json:"sources"`
	Phone   Phone  `json:"phone"`
	// heap objects and stacks before the process made anything
	IdleByteCount int64 `json:"idle_bytes"`
	// since the report before: the highest heap objects and stacks, the
	// highest Go total, and the garbage collections
	HighestByteCount        int64  `json:"highest_bytes"`
	HighestGoTotalByteCount int64  `json:"highest_go_total_bytes"`
	CollectionCount         uint64 `json:"collections"`
	// the application's packets the device refused, for any reason
	RefusedPacketCount int64 `json:"refused_packets"`
	// how often the device began to drop new flows and dns questions because
	// its process was over its memory limit, and the lines that say so
	MemoryDropLines     []string `json:"memory_drop_lines"`
	RootUsedByteCount   int64    `json:"root_used_bytes"`
	RootBudgetByteCount int64    `json:"root_budget_bytes"`
	// the exits the device holds, each as its window and its id
	Exits []string `json:"exits"`
	// with Config.OneExit: how often the device was given its provider since it
	// started, and so how many exits it can have had
	ProviderOfferCount int64 `json:"provider_offers"`
}

func WriteLine(connection net.Conn, value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = connection.Write(append(line, '\n'))
	return err
}

// Reads one line byte by byte: what follows it belongs to the next reader.
func ReadLine(connection net.Conn, value any) error {
	line := []byte{}
	var b [1]byte
	for {
		if _, err := io.ReadFull(connection, b[:]); err != nil {
			return err
		}
		if b[0] == '\n' {
			return json.Unmarshal(line, value)
		}
		line = append(line, b[0])
	}
}

// A batch on the packets' connection: its byte count, then its packets, each
// behind its own length, as SendPacketBatch takes them.
func AppendBatch(b []byte, packets [][]byte) []byte {
	start := len(b)
	b = append(b, 0, 0, 0, 0)
	for _, packet := range packets {
		b = binary.BigEndian.AppendUint16(b, uint16(len(packet)))
		b = append(b, packet...)
	}
	binary.BigEndian.PutUint32(b[start:], uint32(len(b)-start-4))
	return b
}

func ReadBatch(connection io.Reader, batch []byte) (byteCount int, packetCount int, err error) {
	var head [4]byte
	if _, err := io.ReadFull(connection, head[:]); err != nil {
		return 0, 0, err
	}
	byteCount = int(binary.BigEndian.Uint32(head[:]))
	if len(batch) < byteCount {
		return 0, 0, fmt.Errorf("a batch of %d bytes, want %d at most", byteCount, len(batch))
	}
	if _, err := io.ReadFull(connection, batch[:byteCount]); err != nil {
		return 0, 0, err
	}
	for offset := 0; offset < byteCount; packetCount += 1 {
		if byteCount < offset+2 {
			return 0, 0, errors.New("a batch ends inside a packet")
		}
		offset += 2 + int(binary.BigEndian.Uint16(batch[offset:]))
		if byteCount < offset {
			return 0, 0, errors.New("a batch ends inside a packet")
		}
	}
	return byteCount, packetCount, nil
}
