package wire

import (
	"fmt"
	"net/netip"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	pb "task4/internal/protocol"
)

func NewViewerJoin(seq int64, gameName, playerName string) (*pb.GameMessage, error) {
	playerName = strings.TrimSpace(playerName)
	if seq < 0 {
		return nil, fmt.Errorf("номер Join не может быть отрицательным")
	}
	if len(playerName) == 0 || len(playerName) > 24 || !utf8.ValidString(playerName) {
		return nil, fmt.Errorf("имя игрока должно занимать 1–24 байта UTF-8")
	}
	// Имя игры берём из каталога без нормализации: оно должно совпасть
	// с именем в анонсе ведущего.
	if len(gameName) == 0 || len(gameName) > 32 || !utf8.ValidString(gameName) {
		return nil, fmt.Errorf("имя игры должно занимать 1–32 байта UTF-8")
	}

	return &pb.GameMessage{
		MsgSeq:          proto.Int64(seq),
		ProtocolVersion: proto.Uint32(2),
		GameName:        proto.String(gameName),
		Type: &pb.GameMessage_Join{
			Join: &pb.GameMessage_JoinMsg{
				GameName:        proto.String(gameName),
				PlayerName:      proto.String(playerName),
				RequestedStatus: pb.PlayerStatus_VIEWING.Enum(),
			},
		},
	}, nil
}

// MatchViewerJoinACK проверяет ACK для уже отправленного Join.
// receiver_id — ID клиента, выделенный ведущим.
func MatchViewerJoinACK(
	msg *pb.GameMessage,
	from, master netip.AddrPort,
	gameName string,
	joinSeq int64,
) (playerID int32, ok bool) {
	if msg == nil || !master.IsValid() || from != master ||
		msg.GetAck() == nil || msg.GetProtocolVersion() != 2 ||
		msg.GetGameName() != gameName ||
		msg.MsgSeq == nil || msg.GetMsgSeq() != joinSeq ||
		msg.ReceiverId == nil || msg.GetReceiverId() <= 0 {
		return 0, false
	}
	return msg.GetReceiverId(), true
}
