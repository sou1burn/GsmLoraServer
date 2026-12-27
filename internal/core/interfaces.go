package core

import (
	"context"
	"net"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/internal/models"
)

type Message interface {
	Type() string
}

type MeasurementHandler interface {
	ProcessPacketData(packet *telemetryv1.Packet) error
	ProcessInterfaceSettingChange(params *telemetryv1.LoRaParams) error
	GetAllSessions(ctx context.Context) ([]models.Session, error)
	SendAllSessions(conn net.Conn, data string) error
	SaveSession(ctx context.Context, session models.Session) error
	RemoveSession(ctx context.Context, sessionId int64) error
	AddPendingMessage(typ Message)
	GetAllSessionMeasurements(ctx context.Context, sessionId int64) ([]models.Packet, error)
	SendSessionPackets(sessionId int64, packets []models.Packet) error
	SetSettingsForSession(ctx context.Context, params models.Params) error
	AddClient(conn net.Conn)
	RemoveClient(conn net.Conn)
	Broadcast(msg string) error
}
