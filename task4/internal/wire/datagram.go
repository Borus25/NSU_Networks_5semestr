package wire

import (
	"errors"
	"fmt"
	"unicode/utf8"

	pb "task4/internal/protocol"

	"google.golang.org/protobuf/proto"
)

const (
	ProtocolVersion uint32 = 2
	MaxDatagramSize        = 1200
)

var (
	ErrDatagramTooLarge = errors.New("datagram exceeds 1200 bytes")
	ErrProtocolVersion  = errors.New("unsupported protocol version")
)

func EncodeDatagram(m *pb.GameMessage) ([]byte, error) {
	if err := validateEnvelope(m); err != nil {
		return nil, err
	}
	data, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal GameMessage: %w", err)
	}
	if len(data) > MaxDatagramSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrDatagramTooLarge, len(data))
	}
	return data, nil
}

func DecodeDatagram(data []byte) (*pb.GameMessage, error) {
	if len(data) > MaxDatagramSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrDatagramTooLarge, len(data))
	}
	m := new(pb.GameMessage)
	if err := proto.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("unmarshal GameMessage: %w", err)
	}
	if err := validateEnvelope(m); err != nil {
		return nil, err
	}
	return m, nil
}

func validateEnvelope(m *pb.GameMessage) error {
	if m == nil {
		return errors.New("nil GameMessage")
	}
	if m.ProtocolVersion == nil || m.GetProtocolVersion() != ProtocolVersion {
		return ErrProtocolVersion
	}
	if m.MsgSeq == nil || m.GetMsgSeq() < 0 {
		return errors.New("missing or negative msg_seq")
	}
	if m.GetType() == nil {
		return errors.New("missing GameMessage payload")
	}
	if m.GetDiscover() == nil && m.GetAnnouncement() == nil {
		name := m.GetGameName()
		if len(name) == 0 || len(name) > 32 || !utf8.ValidString(name) {
			return errors.New("invalid or missing game_name")
		}
	}
	return nil
}

func NewDiscover(seq int64) *pb.GameMessage {
	return &pb.GameMessage{
		MsgSeq:          proto.Int64(seq),
		ProtocolVersion: proto.Uint32(ProtocolVersion),
		Type: &pb.GameMessage_Discover{
			Discover: &pb.GameMessage_DiscoverMsg{},
		},
	}
}

func NewAnnouncement(seq int64, games ...*pb.GameAnnouncement) *pb.GameMessage {
	return &pb.GameMessage{
		MsgSeq:          proto.Int64(seq),
		ProtocolVersion: proto.Uint32(ProtocolVersion),
		Type: &pb.GameMessage_Announcement{
			Announcement: &pb.GameMessage_AnnouncementMsg{Games: games},
		},
	}
}
