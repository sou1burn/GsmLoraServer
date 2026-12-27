package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/internal/core"
	"github.com/sou1burn/GsmLoraServer/internal/esp"
	"github.com/sou1burn/GsmLoraServer/internal/handlers"
	"github.com/sou1burn/GsmLoraServer/internal/models"
)

const statusTimeout = 120 * time.Second

type lockedConn struct {
	net.Conn
	mu sync.Mutex
}

func (c *lockedConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Conn.Write(b)
}

type DeviceStatus struct {
	LastUpdated time.Time
	Status      telemetryv1.DeviceStatus
}

type Server struct {
	mutex                sync.Mutex
	measurementHandler   core.MeasurementHandler
	connector            esp.Connector
	SlaveState           DeviceStatus
	MasterState          DeviceStatus
	isMeasurementStarted atomic.Bool
	monitorOnce          sync.Once
	conns                sync.WaitGroup
	connMu               sync.Mutex
	tracked              map[net.Conn]struct{}
}

func NewServer(h core.MeasurementHandler, connector esp.Connector) *Server {
	return &Server{
		measurementHandler: h,
		connector:          connector,
		SlaveState:         DeviceStatus{},
		MasterState:        DeviceStatus{},
		tracked:            make(map[net.Conn]struct{}),
	}
}

func (s *Server) StartServer(ctx context.Context, port string) error {
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return fmt.Errorf("listen on port %s: %w", port, err)
	}
	return s.Serve(ctx, ln)
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer ln.Close()
	log.Printf("Server started listening on %v", ln.Addr())
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			log.Printf("error accepting connection: %v", err)
			continue
		}
		s.conns.Go(func() {
			if err := s.HandleConnection(ctx, conn); err != nil {
				log.Printf("Error handling connection: %v", err)
			}
		})
	}
}

func (s *Server) HandleConnection(ctx context.Context, conn net.Conn) error {
	conn = &lockedConn{Conn: conn}
	log.Printf("Client connected from %s", conn.RemoteAddr())
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		s.measurementHandler.RemoveClient(conn)
		if s.connector.GetConn() == conn {
			s.connector.SetConnected(false)
			s.connector.SetConn(nil)
			log.Printf("ESP disconnected: %s", conn.RemoteAddr())
		}
		_ = conn.Close()
	}()
	s.trackConn(conn)
	defer s.untrackConn(conn)
	scanner := bufio.NewScanner(conn)

	for scanner.Scan() {
		message := scanner.Text()
		log.Printf("Got message: %s", message)
		parsedMsg, err := handlers.ParseClientMessage(message)

		if err != nil {
			log.Printf("Error parsing message: %v", err)
			s.replyError(conn, err)
			continue
		}

		log.Printf("Parsed message type: %T", parsedMsg)
		switch msg := parsedMsg.(type) {
		case handlers.SetSettingsMessage:
			s.isMeasurementStarted.Store(false)
			s.measurementHandler.AddClient(conn)
			params := msg.Params.GetParams()
			if s.connector.IsConnected() {
				s.HandleSetSettings(conn, params)
			} else {
				log.Printf("Client %s waiting for esp connection", conn.RemoteAddr())
				s.measurementHandler.AddPendingMessage(msg)
			}

		case handlers.StartMeasurementMessage:
			s.isMeasurementStarted.Store(true)
			s.measurementHandler.AddClient(conn)
			if s.connector.IsConnected() {
				s.handleStartMeasurement(connCtx, conn, msg.SessionId)
			} else {
				log.Printf("Client %s waiting for esp connection", conn.RemoteAddr())
				s.measurementHandler.AddPendingMessage(msg)
			}

		case handlers.GetMeasurementSessionsMessage: //esp not used here
			s.measurementHandler.AddClient(conn)
			s.HandleGetMeasurementSessions(connCtx, conn)
			s.mutex.Lock()
			master, slave := s.MasterState.Status, s.SlaveState.Status
			s.mutex.Unlock()
			if master != telemetryv1.DeviceStatus_DEVICE_STATUS_UNSPECIFIED {
				s.write(conn, renderDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_MASTER, master))
			}
			if slave != telemetryv1.DeviceStatus_DEVICE_STATUS_UNSPECIFIED {
				s.write(conn, renderDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_SLAVE, slave))
			}

		case handlers.AddSessionMessage: //esp not used here
			s.measurementHandler.AddClient(conn)
			s.HandleAddSession(connCtx, conn, msg.ToModel())

		case handlers.RemoveSessionMessage: // esp not used here
			s.measurementHandler.AddClient(conn)
			s.HandleRemoveSession(connCtx, conn, msg.SessionId)

		case handlers.EspMessage:
			log.Printf("Esp message received: %v", msg)
			s.HandleEspConnection(conn)
			if err := s.SendDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_MASTER, telemetryv1.DeviceStatus_DEVICE_STATUS_CONNECTED); err != nil {
				log.Printf("Error sending master status: %v", err)
			}
			s.StartStatusMonitor()
		case handlers.IncomingMeasurementMessage:
			log.Printf("Received incoming measurement: %v", msg)
			if !s.isMeasurementStarted.Load() {
				log.Printf("Measurement has not started, skip packet")
				break
			}
			if err := s.measurementHandler.ProcessPacketData(msg.Packet); err != nil {
				log.Printf("Error processing packet: %v", err)
			}
		case handlers.SettingsAckMessage:
			log.Printf("Received settings ack: %v", msg)
			if err := s.SendStatus(renderSettingsConfirmed(msg.Applied)); err != nil {
				log.Printf("Error sending settings ack: %v", err)
			}
			applied := msg.Applied.GetApplied()
			s.SetSettingsForSession(ctx, models.Params{Sf: applied.GetSf(), Tx: applied.GetTx(), Bandwidth: applied.GetBw()})
		case handlers.AckMessage:
			log.Printf("Received ack message: %v", msg)
			if err := s.SendDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_MASTER, telemetryv1.DeviceStatus_DEVICE_STATUS_CONNECTED); err != nil {
				log.Printf("Error sending master status: %v", err)
			}
		case handlers.ErrMessage:
			log.Printf("Received err message from master: %v", msg)
		case handlers.UnknownMessage:
			log.Printf("Unknown message type: %v", message)
			s.replyError(conn, fmt.Errorf("unknown command: %s", message))
		case handlers.StatusChangedMessage:
			log.Printf("New device status: %v", msg.Event)
			if err := s.SendDeviceStatus(msg.Event.GetDevice(), msg.Event.GetStatus()); err != nil {
				log.Printf("Error sending device status: %v", err)
			}
		default:
			log.Printf("Unhandled message type: %T", msg)
		}
	}
	if err := scanner.Err(); err != nil {
		log.Println("Error reading:", err.Error())
		return err
	}
	return nil
}

func (s *Server) write(conn net.Conn, msg string) {
	if _, err := conn.Write([]byte(msg + "\n")); err != nil {
		log.Printf("Error writing to %s: %v", conn.RemoteAddr(), err)
	}
}

func (s *Server) replyError(conn net.Conn, err error) {
	if conn == s.connector.GetConn() {
		return
	}
	s.write(conn, "ERROR: "+err.Error())
}

func (s *Server) HandleSetSettings(conn net.Conn, params *telemetryv1.LoRaParams) {
	if err := s.measurementHandler.ProcessInterfaceSettingChange(params); err != nil {
		log.Printf("Error sending interface request: %v", err)
		s.replyError(conn, err)
	}
}

func (s *Server) handleStartMeasurement(ctx context.Context, conn net.Conn, sessionId int64) {
	if err := s.connector.SendCommand("START_MEASUREMENT", sessionId); err != nil {
		log.Printf("Error processing interface request: %v", err)
		s.replyError(conn, err)
	}
	go func() {
		packets, err := s.measurementHandler.GetAllSessionMeasurements(ctx, sessionId)
		if err != nil {
			log.Printf("Error getting session measurements: %v", err)
		}
		if packets != nil {
			err = s.measurementHandler.SendSessionPackets(sessionId, packets)
			if err != nil {
				log.Printf("Error sending session packets: %v", err)
			}
		}
	}()
}

var showZone = time.FixedZone("MSK", 3*3600)

func displayTime(value string) string {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02 15:04:05.999999999", value, time.UTC)
	}
	if err != nil {
		return value
	}
	return t.In(showZone).Format("2006-01-02 15:04:05.999999999 -0700 MST")
}

func (s *Server) HandleGetMeasurementSessions(ctx context.Context, conn net.Conn) {
	go func() {
		sessions, err := s.measurementHandler.GetAllSessions(ctx)
		if err != nil {
			log.Printf("Error getting sessions: %v", err)
			s.replyError(conn, err)
			return
		}
		var parts []string
		for _, session := range sessions {
			var str string
			start, end := displayTime(session.StartTime), displayTime(session.EndTime)
			if session.Bandwidth == 0 || session.Sf == 0 {
				str = fmt.Sprintf("[%d, %s, %s, %s, %d, -]", session.Id, session.Name, start, end, session.Count)
			} else {
				str = fmt.Sprintf("[%d, %s, %s, %s, %d, %f, %f, %f]", session.Id, session.Name, start, end, session.Count, session.Sf, session.Bandwidth, session.Tx)
			}
			parts = append(parts, str)
		}
		err = s.measurementHandler.SendAllSessions(conn, strings.Join(parts, ", "))
		if err != nil {
			log.Printf("Error sending sessions to client: %v", err)
			return
		}
	}()
}

func (s *Server) HandleAddSession(ctx context.Context, conn net.Conn, session models.Session) {
	err := s.measurementHandler.SaveSession(ctx, session)
	if err != nil {
		log.Printf("Error saving session: %v", err)
		s.replyError(conn, err)
		return
	}
	log.Printf("Session saved: %v", session)
}

func (s *Server) HandleRemoveSession(ctx context.Context, conn net.Conn, sessionId int64) {
	err := s.measurementHandler.RemoveSession(ctx, sessionId)
	if err != nil {
		log.Printf("Error removing session: %v", err)
		s.replyError(conn, err)
		return
	}
	log.Printf("Session removed: %v", sessionId)
}

func (s *Server) HandleEspConnection(conn net.Conn) {
	s.connector.SetConn(conn)
	s.connector.SetConnected(true)
	log.Printf("Connection from esp: %v", conn.RemoteAddr().String())
	log.Printf("ESP_OK")
}

func (s *Server) SendDeviceStatus(device telemetryv1.DeviceKind, status telemetryv1.DeviceStatus) error {
	state := &s.MasterState
	if device == telemetryv1.DeviceKind_DEVICE_KIND_SLAVE {
		state = &s.SlaveState
	}
	s.mutex.Lock()
	state.Status = status
	state.LastUpdated = time.Now()
	s.mutex.Unlock()

	msg := renderDeviceStatus(device, status)
	log.Printf("Sending status: %s", msg)
	return s.SendStatus(msg)
}

func renderDeviceStatus(device telemetryv1.DeviceKind, status telemetryv1.DeviceStatus) string {
	name := "SLAVE_STATUS"
	if device == telemetryv1.DeviceKind_DEVICE_KIND_MASTER {
		name = "MASTER_STATUS"
	}
	return name + " " + strings.TrimPrefix(status.String(), "DEVICE_STATUS_")
}

func renderSettingsConfirmed(c *telemetryv1.SettingsConfirmed) string {
	p := c.GetApplied()
	return fmt.Sprintf("SETTINGS_ACK: SF: %f, BW: %f, TX: %f", p.GetSf(), p.GetBw(), p.GetTx())
}

func (s *Server) SendStatus(status string) error {
	return s.measurementHandler.Broadcast(status)
}

func (s *Server) StartStatusMonitor() {
	s.monitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()

			for range ticker.C {
				s.checkAndUpdateStatus()
			}
		}()
	})
}

func isStale(state DeviceStatus) bool {
	return !state.LastUpdated.IsZero() && time.Since(state.LastUpdated) > statusTimeout && state.Status != telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED
}

func (s *Server) checkAndUpdateStatus() {
	s.mutex.Lock()
	masterStale, slaveStale := isStale(s.MasterState), isStale(s.SlaveState)
	s.mutex.Unlock()

	if masterStale {
		log.Printf("Master state did not update for over 2 mins, change to DISCONNECTED")
		if err := s.SendDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_MASTER, telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED); err != nil {
			log.Printf("Error sending master status: %v", err)
		}
	}
	if slaveStale {
		log.Printf("Slave state did not update for over 2 mins, change to DISCONNECTED")
		if err := s.SendDeviceStatus(telemetryv1.DeviceKind_DEVICE_KIND_SLAVE, telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED); err != nil {
			log.Printf("Error sending slave status: %v", err)
		}
	}
}

func (s *Server) SetSettingsForSession(ctx context.Context, params models.Params) {
	go func() {
		err := s.measurementHandler.SetSettingsForSession(ctx, params)
		if err != nil {
			log.Printf("Error setting settings for session: %v", err)
			if err := s.SendStatus("ALREADY_SET"); err != nil {
				log.Printf("Error sending ALREADY_SET: %v", err)
			}
		}
	}()
}

func (s *Server) trackConn(conn net.Conn) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.tracked != nil {
		s.tracked[conn] = struct{}{}
	}
}

func (s *Server) untrackConn(conn net.Conn) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	delete(s.tracked, conn)
}

func (s *Server) Shutdown() {
	s.connMu.Lock()
	for conn := range s.tracked {
		_ = conn.Close()
	}
	s.connMu.Unlock()
	s.conns.Wait()
}
