//go:build linux

package main

import (
	"sync/atomic"

	"google.golang.org/protobuf/proto"

	"task4/internal/localgame"
	pb "task4/internal/protocol"
)

type hostedFrame struct {
	announcement *pb.GameAnnouncement
	snapshot     localgame.Snapshot
}

type hostedGames struct {
	active     atomic.Pointer[pb.GameAnnouncement]
	generation atomic.Uint64
	frame      atomic.Pointer[hostedFrame]
	commands   atomic.Pointer[hostedMatchCommands]
}

func (h *hostedGames) clear() {
	h.commands.Store(nil)
	if h.active.Swap(nil) != nil {
		h.generation.Add(1)
	}
	h.frame.Store(nil)
}

// Каждый вызов создаёт новое сообщение. После Store его не меняем:
// сетевой цикл может кодировать его одновременно с обновлением счёта.
func (h *hostedGames) update(
	name, player string,
	cfg localgame.Config,
	s localgame.Snapshot,
) {
	if !s.Alive {
		h.clear()
		return
	}

	announcement := &pb.GameAnnouncement{
		GameName: proto.String(name),
		CanJoin:  proto.Bool(false),
		Config: &pb.GameConfig{
			Width:        proto.Int32(int32(cfg.Width)),
			Height:       proto.Int32(int32(cfg.Height)),
			FoodStatic:   proto.Int32(int32(cfg.FoodStatic)),
			StateDelayMs: proto.Int32(int32(cfg.Tick.Milliseconds())),
		},
		Players: &pb.GamePlayers{
			Players: []*pb.GamePlayer{{
				Id:     proto.Int32(1),
				Name:   proto.String(player),
				Score:  proto.Int32(int32(s.Score)),
				Role:   pb.NodeRole_MASTER.Enum(),
				Status: pb.PlayerStatus_PLAYING.Enum(),
			}},
		},
	}

	h.active.Store(announcement)
	h.frame.Store(&hostedFrame{
		announcement: announcement,
		snapshot:     s,
	})
}
