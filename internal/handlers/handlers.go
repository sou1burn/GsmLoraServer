package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/internal/models"
)

func ParsePacketData(response string) (*telemetryv1.Packet, error) {
	var raw struct {
		models.Packet
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal([]byte(response), &raw); err != nil {
		return nil, err
	}
	packet := raw.Packet
	packet.Timestamp = time.Now().UTC().Truncate(time.Millisecond)
	if raw.Timestamp != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw.Timestamp)
		if err != nil {
			log.Printf("Invalid packet timestamp %q, using receive time: %v", raw.Timestamp, err)
		} else {
			packet.Timestamp = ts.UTC()
		}
	}
	return PacketFromModel(packet), nil
}

func PacketToModel(p *telemetryv1.Packet) *models.Packet {
	return &models.Packet{
		MeasurementId: int(p.GetMeasurementId()),
		PacketNum:     int(p.GetPacketNum()),
		RSSI:          p.GetRssi(),
		SNRL:          p.GetSnr(),
		Coordinate: models.Coordinate{
			Latitude:  p.GetCoordinate().GetLatitude(),
			Longitude: p.GetCoordinate().GetLongitude(),
		},
		Hdop:      p.GetHdop(),
		Timestamp: p.GetTimestamp().AsTime(),
	}
}

func PacketFromModel(m models.Packet) *telemetryv1.Packet {
	return &telemetryv1.Packet{
		MeasurementId: int64(m.MeasurementId),
		PacketNum:     int32(m.PacketNum),
		Rssi:          m.RSSI,
		Snr:           m.SNRL,
		Coordinate: &telemetryv1.Coordinate{
			Latitude:  m.Coordinate.Latitude,
			Longitude: m.Coordinate.Longitude,
		},
		Hdop:      m.Hdop,
		Timestamp: timestamppb.New(m.Timestamp),
	}
}

type Message interface {
	Type() string
}

type SetSettingsMessage struct {
	Params *telemetryv1.SetSettings
}

type StartMeasurementMessage struct {
	SessionId int64
}

type GetMeasurementSessionsMessage struct{}

type AddSessionMessage struct {
	Command *telemetryv1.AddSession
}

func (m AddSessionMessage) ToModel() models.Session {
	return models.Session{
		Id:        int(m.Command.GetId()),
		Name:      m.Command.GetName(),
		StartTime: m.Command.GetStartTime().AsTime().Format(time.RFC3339Nano),
		EndTime:   m.Command.GetEndTime().AsTime().Format(time.RFC3339Nano),
		Count:     int(m.Command.GetCount()),
	}
}

type RemoveSessionMessage struct {
	SessionId int64
}

type IncomingMeasurementMessage struct {
	Packet    *telemetryv1.Packet
	SessionId int
}

type EspMessage struct{}

type SettingsAckMessage struct {
	Applied *telemetryv1.SettingsConfirmed
}

type AckMessage struct{}

type ErrMessage struct {
	Error string
}

type StatusChangedMessage struct {
	Event *telemetryv1.DeviceStatusChanged
}

type UnknownMessage struct{}

func (m SetSettingsMessage) Type() string            { return "SET_SETTINGS" }
func (m StartMeasurementMessage) Type() string       { return "START_MEASUREMENT" }
func (m GetMeasurementSessionsMessage) Type() string { return "GET_MEASUREMENT_SESSIONS" }
func (m AddSessionMessage) Type() string             { return "ADD_SESSION" }
func (m RemoveSessionMessage) Type() string          { return "REMOVE_SESSION" }
func (m UnknownMessage) Type() string                { return "UNKNOWN" }
func (m EspMessage) Type() string                    { return "ESP_IDENTIFY" }
func (m IncomingMeasurementMessage) Type() string    { return "ESP_MEASUREMENT" }
func (m AckMessage) Type() string                    { return "ACK" }
func (m ErrMessage) Type() string                    { return "ERROR" }
func (m StatusChangedMessage) Type() string          { return "STATUS_CHANGED" }
func (m SettingsAckMessage) Type() string            { return "SETTINGS_ACK" }

func ParseClientMessage(message string) (Message, error) {
	if strings.HasPrefix(message, "SET_SETTINGS") {
		var sf, bw, tx float32
		_, err := fmt.Sscanf(message, "SET_SETTINGS: SF=%f, TX=%f, BW=%f", &sf, &tx, &bw)
		if err != nil {
			return nil, fmt.Errorf("error parsing SET_SETTINGS: %w", err)
		}
		return SetSettingsMessage{Params: &telemetryv1.SetSettings{
			Params: &telemetryv1.LoRaParams{Sf: sf, Tx: tx, Bw: bw},
		}}, nil

	} else if strings.HasPrefix(message, "START_MEASUREMENT") {
		cleaned := strings.TrimPrefix(message, "START_MEASUREMENT: ")
		sessionId, err := strconv.ParseInt(strings.TrimSpace(cleaned), 0, 64)
		if err != nil {
			return nil, fmt.Errorf("error parsing START_MEASUREMENT: %w", err)
		}
		return StartMeasurementMessage{SessionId: sessionId}, nil

	} else if strings.HasPrefix(message, "GET_MEASUREMENT_SESSIONS") {
		return GetMeasurementSessionsMessage{}, nil

	} else if strings.HasPrefix(message, "ADD_SESSION") {
		sessionStr := strings.TrimPrefix(message, "ADD_SESSION: ")
		session, err := ParseSession(sessionStr)
		if err != nil {
			log.Printf("error parsing ADD_SESSION: %v", err)
			return nil, err
		}
		return session, nil

	} else if strings.HasPrefix(message, "REMOVE_SESSION") {
		sessionId, err := ParseRemoveSessionMessage(message)
		if err != nil {
			log.Printf("error parsing REMOVE_SESSION: %v", err)
			return nil, err
		}
		return RemoveSessionMessage{SessionId: sessionId}, nil

	} else if strings.HasPrefix(message, "IDENTIFY") {
		return EspMessage{}, nil

	} else if strings.HasPrefix(message, "MEASUREMENT:") {
		return ParseIncomingMeasurement(message)

	} else if strings.HasPrefix(message, "ACK: SSET") {
		var sf, bw, tx float32
		_, err := fmt.Sscanf(message, "ACK: SSET SF%f,BW%f,TX%f", &sf, &bw, &tx)
		if err != nil {
			return nil, fmt.Errorf("error parsing ACK: SSET: %w", err)
		}
		return SettingsAckMessage{Applied: &telemetryv1.SettingsConfirmed{
			Applied: &telemetryv1.LoRaParams{Sf: sf, Tx: tx, Bw: bw}}}, nil
	} else if strings.HasPrefix(message, "ACK") {
		return AckMessage{}, nil

	} else if strings.Contains(message, "ERROR") {
		return ErrMessage{Error: message}, nil

	} else if strings.Contains(message, "MASTER_STATUS") {
		return statusChanged("MASTER_STATUS ", telemetryv1.DeviceKind_DEVICE_KIND_MASTER, message), nil

	} else if strings.Contains(message, "SLAVE_STATUS") {
		return statusChanged("SLAVE_STATUS ", telemetryv1.DeviceKind_DEVICE_KIND_SLAVE, message), nil
	}

	return UnknownMessage{}, nil
}

func ToClientCommand(m Message) (*telemetryv1.ClientCommand, error) {
	switch msg := m.(type) {
	case SetSettingsMessage:
		return &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_SetSettings{SetSettings: msg.Params}}, nil
	case StartMeasurementMessage:
		return &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_StartMeasurement{
			StartMeasurement: &telemetryv1.StartMeasurement{SessionId: msg.SessionId}}}, nil
	case GetMeasurementSessionsMessage:
		return &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_GetMeasurementSessions{
			GetMeasurementSessions: &telemetryv1.GetMeasurementSessions{}}}, nil
	case AddSessionMessage:
		return &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_AddSession{AddSession: msg.Command}}, nil
	case RemoveSessionMessage:
		return &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_RemoveSession{
			RemoveSession: &telemetryv1.RemoveSession{SessionId: msg.SessionId}}}, nil
	}
	return nil, fmt.Errorf("%T is not a client command", m)
}

func FromClientCommand(cmd *telemetryv1.ClientCommand) (Message, error) {
	switch p := cmd.GetPayload().(type) {
	case *telemetryv1.ClientCommand_SetSettings:
		return SetSettingsMessage{Params: p.SetSettings}, nil
	case *telemetryv1.ClientCommand_StartMeasurement:
		return StartMeasurementMessage{SessionId: p.StartMeasurement.GetSessionId()}, nil
	case *telemetryv1.ClientCommand_GetMeasurementSessions:
		return GetMeasurementSessionsMessage{}, nil
	case *telemetryv1.ClientCommand_AddSession:
		return AddSessionMessage{Command: p.AddSession}, nil
	case *telemetryv1.ClientCommand_RemoveSession:
		return RemoveSessionMessage{SessionId: p.RemoveSession.GetSessionId()}, nil
	}
	return nil, fmt.Errorf("empty ClientCommand payload")
}

func statusChanged(prefix string, device telemetryv1.DeviceKind, message string) StatusChangedMessage {
	status := telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED
	if strings.TrimPrefix(message, prefix) == "ISALIVE" {
		status = telemetryv1.DeviceStatus_DEVICE_STATUS_CONNECTED
	}
	return StatusChangedMessage{Event: &telemetryv1.DeviceStatusChanged{Device: device, Status: status}}
}

func ParseSession(data string) (AddSessionMessage, error) {
	cleaned := strings.TrimPrefix(data, "ADD_SESSION: ")
	cleaned = strings.Trim(strings.TrimSpace(cleaned), "[]")

	parts := strings.Split(cleaned, ",")
	if len(parts) != 5 {
		log.Printf("Error parsing session: %v, got len: %v", data, len(parts))
		return AddSessionMessage{}, errors.New("invalid session format")
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}

	sessionID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return AddSessionMessage{}, fmt.Errorf("invalid session id: %w", err)
	}
	count, err := strconv.ParseInt(parts[4], 10, 32)
	if err != nil {
		return AddSessionMessage{}, fmt.Errorf("invalid points: %w", err)
	}
	startTime, err := parseSessionTime(parts[2])
	if err != nil {
		return AddSessionMessage{}, fmt.Errorf("invalid start_time: %w", err)
	}
	endTime, err := parseSessionTime(parts[3])
	if err != nil {
		return AddSessionMessage{}, fmt.Errorf("invalid end_time: %w", err)
	}
	return AddSessionMessage{
		Command: &telemetryv1.AddSession{
			Id:        sessionID,
			Name:      parts[1],
			StartTime: timestamppb.New(startTime),
			EndTime:   timestamppb.New(endTime),
			Count:     int32(count),
		},
	}, nil
}

func parseSessionTime(value string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q: expected RFC3339 with timezone", value)
	}
	return ts.UTC(), nil
}

func ParseRemoveSessionMessage(message string) (int64, error) {
	cleaned := strings.TrimPrefix(message, "REMOVE_SESSION: ")

	sessionID, err := strconv.ParseInt(strings.TrimSpace(cleaned), 0, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid session ID: %w", err)
	}

	return sessionID, nil
}

func ParseIncomingMeasurement(message string) (IncomingMeasurementMessage, error) {
	cleaned, ok := strings.CutPrefix(message, "MEASUREMENT:")
	if !ok {
		return IncomingMeasurementMessage{}, errors.New("error parsing incoming measurement: no MEASUREMENT: prefix")
	}
	data, err := ParsePacketData(cleaned)
	if err != nil {
		return IncomingMeasurementMessage{}, fmt.Errorf("error parsing incoming measurement: %w", err)
	}
	return IncomingMeasurementMessage{Packet: data}, nil
}
