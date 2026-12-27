package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/internal/core"
	"github.com/sou1burn/GsmLoraServer/internal/esp"
	"github.com/sou1burn/GsmLoraServer/internal/handlers"
	"github.com/sou1burn/GsmLoraServer/internal/models"
)

const measurementTimeout = 15 * time.Second

type measurementBuffer struct {
	packets  []*telemetryv1.Packet
	deadline time.Time
}

type PendingMessage struct {
	Type      handlers.Message
	Timestamp time.Time
}

type Repository interface {
	Save(ctx context.Context, packet *models.Packet, sessionId int64) error
	SaveSession(ctx context.Context, session models.Session) error
	RemoveSession(ctx context.Context, sessionId int64) error
	GetAllSessions(ctx context.Context) ([]models.Session, error)
	FindBySession(ctx context.Context, sessionId int64) ([]models.Packet, error)
	SessionHasPackets(ctx context.Context, sessionId int64) (bool, error)
	AddSettingsToSession(ctx context.Context, sessionId int64, sf, tx, bw float32) (written bool, err error)
}

var pendingOrder = []string{
	"SET_SETTINGS",
	"START_MEASUREMENT",
}

type DataService struct {
	ctx                 context.Context
	packetChan          chan *telemetryv1.Packet
	Repo                Repository
	mu                  sync.RWMutex
	espConnector        *esp.ESPConnector
	clients             map[net.Conn]struct{}
	PendingMessages     map[string]*PendingMessage
	pendingMessagesLock sync.Mutex
}

func NewDataService(connector *esp.ESPConnector) *DataService {
	service := &DataService{
		ctx:             context.Background(),
		packetChan:      make(chan *telemetryv1.Packet, 100),
		Repo:            nil,
		espConnector:    connector,
		clients:         make(map[net.Conn]struct{}),
		PendingMessages: make(map[string]*PendingMessage, 5),
	}
	return service
}

func (s *DataService) StartProcessing(ctx context.Context) {
	s.ctx = ctx
	go s.processPackets()
	go s.startPendingProcessing()
}

func (s *DataService) GetChannelStatus() (int, int) {
	return len(s.packetChan), cap(s.packetChan)
}

func (s *DataService) GetChannelUsage() float64 {
	current, capacity := s.GetChannelStatus()
	return float64(current) / float64(capacity) * 100
}

func (s *DataService) ProcessPacketData(packet *telemetryv1.Packet) error {
	if packet.GetPacketNum() < 1 || packet.GetPacketNum() > 10 {
		log.Printf("Invalid packet_num %d for measurement_id %d — packet dropped", packet.GetPacketNum(), packet.GetMeasurementId())
		return nil
	}
	log.Printf("Processing packet: %v", packet)
	select {
	case s.packetChan <- packet:
	default:
		fmt.Printf("Channel full, saving data and starting channel drain: %+v\n", packet)
		err := s.Repo.Save(context.WithoutCancel(s.ctx), handlers.PacketToModel(packet), s.espConnector.GetCurrentSession())
		if err != nil {
			log.Printf("Unexpected error while saving data: %v", err)
		}
		go func() {
			err := s.DrainDataChannel()
			if err != nil {
				log.Printf("Error during channel drain: %v", err)
			}
		}()
	}
	log.Printf("Data channel usage :%f", s.GetChannelUsage())

	return nil
}

func (s *DataService) DrainDataChannel() error {
	for {
		select {
		case packet := <-s.packetChan:
			drainCtx := context.WithoutCancel(s.ctx)
			err := s.Repo.Save(drainCtx, handlers.PacketToModel(packet), s.espConnector.GetCurrentSession())
			if err != nil {
				log.Printf("Error saving packet during drain: %v", err)
			}
		default:
			log.Printf("Data channel drain completed")
			return nil
		}
	}
}

func (s *DataService) ProcessInterfaceSettingChange(params *telemetryv1.LoRaParams) error {
	log.Printf("Got params: %+v\n", params)
	return s.espConnector.SendParamsToDevice(params)
}

func (s *DataService) processPackets() {
	buffers := make(map[int64]*measurementBuffer)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	// Отмена контекста останавливает приём пакетов, но не запись уже
	// принятых. Save не должен падать на context canceled.
	saveCtx := context.WithoutCancel(s.ctx)
	for {
		select {
		case <-s.ctx.Done():
			return
		case packet, ok := <-s.packetChan:
			if !ok {
				return
			}
			err := s.Repo.Save(saveCtx, handlers.PacketToModel(packet), s.espConnector.GetCurrentSession())
			if err != nil {
				log.Printf("Error saving packet during processing: %v", err)
			}
			buf, exists := buffers[packet.GetMeasurementId()]
			if !exists {
				buf = &measurementBuffer{packets: make([]*telemetryv1.Packet, 10)}
				buffers[packet.GetMeasurementId()] = buf
			}
			buf.packets[packet.GetPacketNum()-1] = packet
			buf.deadline = time.Now().Add(measurementTimeout)
			if isBufferFull(buf.packets) {
				s.sendAverage(buf.packets)
				delete(buffers, packet.MeasurementId)
			}
		case now := <-ticker.C:
			for id, buf := range buffers {
				if now.After(buf.deadline) {
					s.sendAverage(buf.packets)
					delete(buffers, id)
				}
			}
		}
	}
}

func (s *DataService) sendAverage(packets []*telemetryv1.Packet) {
	if avg := calculateAverage(packets); avg != nil {
		s.SendPacketToClients(avg)
	}
}

func isBufferFull(buffer []*telemetryv1.Packet) bool {
	for i := 0; i < 10; i++ {
		if buffer[i] == nil {
			return false
		}
	}
	return true
}

func calculateAverage(packets []*telemetryv1.Packet) *telemetryv1.Packet {
	var sumRSSI, sumLat, sumLon, sumSNRL float64
	var sumHdop float32
	var last *telemetryv1.Packet
	count := 0

	for _, p := range packets {
		if p == nil {
			continue
		}
		count++
		last = p
		sumRSSI += p.GetRssi()
		sumSNRL += p.GetSnr()
		sumLat += p.GetCoordinate().GetLatitude()
		sumLon += p.GetCoordinate().GetLongitude()
		sumHdop += p.GetHdop()
	}
	if count == 0 {
		return nil
	}

	return &telemetryv1.Packet{
		MeasurementId: last.GetMeasurementId(),
		PacketNum:     0,
		Rssi:          sumRSSI / float64(count),
		Snr:           sumSNRL / float64(count),
		Coordinate: &telemetryv1.Coordinate{
			Latitude:  sumLat / float64(count),
			Longitude: sumLon / float64(count),
		},
		Hdop:      sumHdop / float32(count),
		Timestamp: last.GetTimestamp(),
	}
}

func (s *DataService) processPendingMessages() {
	s.pendingMessagesLock.Lock()
	defer s.pendingMessagesLock.Unlock()
	for _, family := range pendingOrder {
		pending, ok := s.PendingMessages[family]
		if !ok {
			continue
		}
		var err error
		switch family {
		case "SET_SETTINGS":
			err = s.ProcessInterfaceSettingChange(pending.Type.(handlers.SetSettingsMessage).Params.GetParams())
		case "START_MEASUREMENT":
			start, ok := pending.Type.(handlers.StartMeasurementMessage)
			if !ok {
				continue
			}
			err = s.espConnector.SendCommand("START_MEASUREMENT", start.SessionId)
		}
		if err != nil {
			log.Printf("Error processing pending %s: %v", family, err)
			continue
		}
		delete(s.PendingMessages, family)
		log.Printf("Pending %s processed successfully", family)
	}
}

func (s *DataService) SendAllSessions(conn net.Conn, data string) error {
	var err error

	resp := fmt.Sprintf("SESSIONS: %s\n", data)
	log.Printf("Sent message: %s", resp)
	_, err = conn.Write([]byte(resp))
	if err != nil {
		log.Println(fmt.Errorf("error sending message to client: %w", err))
		return err
	}
	log.Printf("Sent all sessions data")
	return nil
}

func (s *DataService) GetAllSessions(ctx context.Context) ([]models.Session, error) {
	sessions, err := s.Repo.GetAllSessions(ctx)
	if err != nil {
		log.Printf("Error getting all sessions: %v", err)
		return nil, err
	}
	return sessions, nil
}

func (s *DataService) SaveSession(ctx context.Context, session models.Session) error {
	err := s.Repo.SaveSession(ctx, session)
	if err != nil {
		log.Printf("Error saving session: %v", err)
		return err
	}
	return nil
}

func (s *DataService) RemoveSession(ctx context.Context, sessionId int64) error {
	err := s.Repo.RemoveSession(ctx, sessionId)
	if err != nil {
		log.Printf("Error removing session: %v", err)
	}
	return err
}

func (s *DataService) AddClient(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.clients[conn]; exists {
		return
	}
	s.clients[conn] = struct{}{}
	log.Printf("Client added: %s. Total clients: %d", conn.RemoteAddr(), len(s.clients))
}

func (s *DataService) RemoveClient(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clients, conn)
}

func (s *DataService) Broadcast(msg string) error {
	s.mu.RLock()
	conns := make([]net.Conn, 0, len(s.clients))
	for conn := range s.clients {
		conns = append(conns, conn)
	}
	s.mu.RUnlock()

	var errs []error
	for _, conn := range conns {
		if _, err := conn.Write([]byte(msg + "\n")); err != nil {
			errs = append(errs, fmt.Errorf("write to %s: %w", conn.RemoteAddr(), err))
		}
	}
	return errors.Join(errs...)
}

func (s *DataService) SendPacketToClients(packet *telemetryv1.Packet) {
	message := fmt.Sprintf("MEASUREMENT: [%s, %f, %f, %f, %f, %f]", packet.GetTimestamp().AsTime().Format(models.TimeLayout), packet.GetRssi(), packet.GetSnr(), packet.GetHdop(), packet.GetCoordinate().GetLatitude(), packet.GetCoordinate().GetLongitude())
	if err := s.Broadcast(message); err != nil {
		log.Printf("Error sending message to client: %v", err)
		return
	}
	log.Printf("Message %s sent to clients", message)
}

func (s *DataService) AddPendingMessage(messageType core.Message) {
	s.pendingMessagesLock.Lock()
	defer s.pendingMessagesLock.Unlock()

	msg := &PendingMessage{
		Type:      messageType,
		Timestamp: time.Now(),
	}

	family := messageType.Type()

	if existing, exists := s.PendingMessages[family]; !exists ||
		msg.Timestamp.After(existing.Timestamp) {
		s.PendingMessages[family] = msg
		log.Printf("Added new pending message: %v", msg)
		return
	}
	log.Printf("Havent added pending message: %v", msg)
}

func (s *DataService) startPendingProcessing() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.PendingTick()
		}
	}
}

func (s *DataService) PendingTick() {
	if !s.espConnector.IsConnected() {
		return
	}
	s.processPendingMessages()
}

func (s *DataService) GetAllSessionMeasurements(ctx context.Context, sessionId int64) ([]models.Packet, error) {
	packets, err := s.Repo.FindBySession(ctx, sessionId)
	if err != nil {
		log.Printf("Error getting all measurements for session: %v", err)
		return nil, err
	}

	return packets, nil
}

func (s *DataService) SendSessionPackets(sessionId int64, packets []models.Packet) error {
	for _, packet := range packets {
		s.SendPacketToClients(handlers.PacketFromModel(packet))
	}
	return nil
}

func (s *DataService) SetSettingsForSession(ctx context.Context, params models.Params) error {
	session := s.espConnector.GetCurrentSession()

	written, err := s.Repo.AddSettingsToSession(ctx, session, params.Sf, params.Tx, params.Bandwidth)
	if err != nil {
		log.Printf("Error adding settings to session: %v", err)
		return err
	}
	if written {
		log.Printf("Added settings: %+v to session: %+v", params, session)
		return nil
	}

	hasPackets, err := s.Repo.SessionHasPackets(ctx, session)
	if err != nil {
		return err
	}
	if hasPackets {
		return errors.New("already set or already have packets for session")
	}
	return nil
}
