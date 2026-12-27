package unit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/cmd/server"
	"github.com/sou1burn/GsmLoraServer/internal/esp"
	"github.com/sou1burn/GsmLoraServer/internal/handlers"
	"github.com/sou1burn/GsmLoraServer/internal/models"
	"github.com/sou1burn/GsmLoraServer/internal/service"
	mocks "github.com/sou1burn/GsmLoraServer/mocks"
)

// mockConn — детерминированный net.Conn в памяти: данные на запись
// аккумулируются и доступны для проверок.
type mockConn struct {
	readBuff  *strings.Reader
	writeBuff *strings.Builder
	mux       sync.RWMutex
	isClosed  bool
}

func newMockConn() *mockConn {
	return &mockConn{
		readBuff:  strings.NewReader(""),
		writeBuff: &strings.Builder{},
		isClosed:  false,
	}
}

func (m *mockConn) SetReadData(data string) { m.readBuff = strings.NewReader(data) }
func (m *mockConn) GetWrittenData() string  { return m.writeBuff.String() }

func (m *mockConn) Close() error {
	m.mux.Lock()
	defer m.mux.Unlock()
	m.isClosed = true
	return nil
}

func (m *mockConn) Read(b []byte) (n int, err error) {
	m.mux.RLock()
	defer m.mux.RUnlock()
	if m.isClosed {
		return 0, errors.New("connection closed")
	}
	return m.readBuff.Read(b)
}

func (m *mockConn) Write(b []byte) (n int, err error) {
	m.mux.RLock()
	defer m.mux.RUnlock()
	if m.isClosed {
		return 0, errors.New("connection closed")
	}
	return m.writeBuff.Write(b)
}

func (m *mockConn) LocalAddr() net.Addr { return nil }
func (m *mockConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
}

func (m *mockConn) SetDeadline(time.Time) error      { return nil }
func (m *mockConn) SetReadDeadline(time.Time) error  { return nil }
func (m *mockConn) SetWriteDeadline(time.Time) error { return nil }

func newServerWithMocks(t *testing.T) (*server.Server, *mocks.MockMeasurementHandler, *mocks.MockConnector) {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)
	handler := mocks.NewMockMeasurementHandler(ctrl)
	connector := mocks.NewMockConnector(ctrl)
	return server.NewServer(handler, connector), handler, connector
}

func TestHandleAddSession_Success(t *testing.T) {
	srv, handler, _ := newServerWithMocks(t)
	conn := newMockConn()
	session := models.Session{
		Id:        1,
		Name:      "Test Session",
		StartTime: "2023-01-01 10:00:00",
		EndTime:   "2023-01-01 11:00:00",
		Count:     10,
	}

	handler.EXPECT().
		SaveSession(gomock.Any(), session).
		Times(1).
		Return(nil)

	srv.HandleAddSession(context.Background(), conn, session)
}

func TestHandleAddSession_Error(t *testing.T) {
	srv, handler, connector := newServerWithMocks(t)
	conn := newMockConn()
	session := models.Session{Id: 1, Name: "Test Session"}
	wantErr := errors.New("database error")

	// replyError отвечает клиенту, только если это не соединение с ESP.
	connector.EXPECT().GetConn().Return(nil).AnyTimes()
	handler.EXPECT().
		SaveSession(gomock.Any(), session).
		Times(1).
		Return(wantErr)

	srv.HandleAddSession(context.Background(), conn, session)

	written := conn.GetWrittenData()
	if !strings.Contains(written, "ERROR") {
		t.Error("при ошибке сохранения клиенту должен отправляться ERROR")
	}
	if !strings.Contains(written, wantErr.Error()) {
		t.Errorf("текст ошибки должен попадать в ответ, записано: %q", written)
	}
}

func TestHandleRemoveSession_Success(t *testing.T) {
	srv, handler, _ := newServerWithMocks(t)
	conn := newMockConn()

	handler.EXPECT().
		RemoveSession(gomock.Any(), int64(1)).
		Times(1).
		Return(nil)

	srv.HandleRemoveSession(context.Background(), conn, 1)
}

func TestHandleGetMeasurementSessions(t *testing.T) {
	srv, handler, _ := newServerWithMocks(t)
	conn := newMockConn()
	sessions := []models.Session{
		{Id: 1, Name: "Session 1", Count: 10},
		{Id: 2, Name: "Session 2", Count: 20},
	}

	handler.EXPECT().
		GetAllSessions(gomock.Any()).
		Times(1).
		Return(sessions, nil)

	done := make(chan string, 1)
	handler.EXPECT().
		SendAllSessions(conn, gomock.Any()).
		Times(1).
		DoAndReturn(func(_ net.Conn, data string) error {
			done <- data
			return nil
		})

	srv.HandleGetMeasurementSessions(context.Background(), conn)

	select {
	case data := <-done:
		if !strings.Contains(data, "Session 1") || !strings.Contains(data, "Session 2") {
			t.Errorf("сессии неправильно отформатированы: %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendAllSessions не вызван за 2 секунды")
	}
}

func TestHandleGetMeasurementSessions_ShowsTimeInMSK(t *testing.T) {
	srv, handler, _ := newServerWithMocks(t)
	conn := newMockConn()
	sessions := []models.Session{
		{Id: 1, Name: "s", StartTime: "2023-01-01 09:00:00", EndTime: "2023-01-01 10:30:00", Count: 10},
		{Id: 2, Name: "old", StartTime: "2025-01-01T10:00:00", Count: 1},
	}
	handler.EXPECT().GetAllSessions(gomock.Any()).Times(1).Return(sessions, nil)

	done := make(chan string, 1)
	handler.EXPECT().SendAllSessions(conn, gomock.Any()).Times(1).
		DoAndReturn(func(_ net.Conn, data string) error { done <- data; return nil })

	srv.HandleGetMeasurementSessions(context.Background(), conn)

	select {
	case data := <-done:
		for _, want := range []string{
			"[1, s, 2023-01-01 12:00:00 +0300 MSK, 2023-01-01 13:30:00 +0300 MSK, 10, -]",
			"[2, old, 2025-01-01T10:00:00, , 1, -]",
		} {
			if !strings.Contains(data, want) {
				t.Errorf("в %q нет %q", data, want)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendAllSessions не вызван за 2 секунды")
	}
}

func TestSendPacketToClients_WireText(t *testing.T) {
	cases := []models.Packet{
		{MeasurementId: 1, PacketNum: 0, RSSI: -70, SNRL: 7.5, Hdop: 0.9, Coordinate: models.Coordinate{Latitude: 59.9, Longitude: 30.3},
			Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 678000000, time.UTC)},
		{MeasurementId: 7, PacketNum: 3, RSSI: -75.5, SNRL: 8.2, Hdop: 1.25, Coordinate: models.Coordinate{Latitude: 48.1173, Longitude: 11.5167},
			Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{},
	}
	for i, m := range cases {
		svc := service.NewDataService(esp.NewESPConnector())
		conn := newMockConn()
		svc.AddClient(conn)

		svc.SendPacketToClients(handlers.PacketFromModel(m))

		want := fmt.Sprintf("MEASUREMENT: [%s, %f, %f, %f, %f, %f]", m.Timestamp.Format(models.TimeLayout),
			m.RSSI, m.SNRL, m.Hdop, m.Coordinate.Latitude, m.Coordinate.Longitude)
		if got := conn.GetWrittenData(); got != want+"\n" {
			t.Errorf("case %d:\n got %q\nwant %q", i, got, want)
		}
	}
}

func TestParsePacketData_InputAcceptance(t *testing.T) {
	full := `{"id":1,"packet_number":3,"rssi":-75.5,"snr":8.2,"coordinate":{"latitude":"48.1173","longitude":"11.5167"},"hdop":0.9,"timestamp":"2023-01-01T00:00:00.123456Z"}`
	ok := map[string]func(*models.Packet) bool{
		"full": func(p *models.Packet) bool {
			return p.MeasurementId == 1 && p.PacketNum == 3 && p.Hdop == 0.9 && p.Timestamp.Nanosecond() == 123456000
		},
		"missing fields → 0":  func(p *models.Packet) bool { return p.MeasurementId == 0 && p.RSSI == 0 },
		"bad timestamp → now": func(p *models.Packet) bool { return time.Since(p.Timestamp) < time.Minute },
		"no timestamp → now":  func(p *models.Packet) bool { return time.Since(p.Timestamp) < time.Minute },
		"receive time in ms": func(p *models.Packet) bool {
			return p.Timestamp.Nanosecond()%1e6 == 0 && p.Timestamp.Location() == time.UTC
		},
		"extra field ignored": func(p *models.Packet) bool { return p.MeasurementId == 2 },
		"timestamp with zone": func(p *models.Packet) bool {
			return p.Timestamp.Equal(time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC))
		},
	}
	inputs := map[string]string{
		"full":                full,
		"missing fields → 0":  `{}`,
		"bad timestamp → now": `{"id":1,"timestamp":"yesterday"}`,
		"no timestamp → now":  `{"id":1}`,
		"extra field ignored": `{"id":2,"foo":1}`,
		"timestamp with zone": `{"timestamp":"2023-01-01T03:00:00+03:00"}`,
		"receive time in ms":  `{"id":1}`,
	}
	for name, in := range inputs {
		p, err := handlers.ParsePacketData(in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if m := handlers.PacketToModel(p); !ok[name](m) {
			t.Errorf("%s: %+v", name, *m)
		}
	}
	for _, bad := range []string{`{bad`, ``, `[]`, `{"coordinate":{"latitude":1.5,"longitude":2.5}}`} {
		if _, err := handlers.ParsePacketData(bad); err == nil {
			t.Errorf("%q: ожидали ошибку", bad)
		}
	}
}

func TestSendDeviceStatus_WireText(t *testing.T) {
	cases := []struct {
		device telemetryv1.DeviceKind
		status telemetryv1.DeviceStatus
		want   string
	}{
		{telemetryv1.DeviceKind_DEVICE_KIND_MASTER, telemetryv1.DeviceStatus_DEVICE_STATUS_CONNECTED, "MASTER_STATUS CONNECTED"},
		{telemetryv1.DeviceKind_DEVICE_KIND_MASTER, telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED, "MASTER_STATUS DISCONNECTED"},
		{telemetryv1.DeviceKind_DEVICE_KIND_SLAVE, telemetryv1.DeviceStatus_DEVICE_STATUS_DISCONNECTED, "SLAVE_STATUS DISCONNECTED"},
	}
	for _, c := range cases {
		srv, handler, _ := newServerWithMocks(t)
		handler.EXPECT().Broadcast(c.want).Times(1).Return(nil)
		if err := srv.SendDeviceStatus(c.device, c.status); err != nil {
			t.Errorf("SendDeviceStatus(%v, %v): %v", c.device, c.status, err)
		}
	}
}

func TestHandleSetSettings_Success(t *testing.T) {
	srv, handler, _ := newServerWithMocks(t)
	conn := newMockConn()
	params := &telemetryv1.LoRaParams{Sf: 7, Tx: 14, Bw: 125}

	handler.EXPECT().
		ProcessInterfaceSettingChange(params).
		Times(1).
		Return(nil)

	srv.HandleSetSettings(conn, params)
}

func TestHandleSetSettings_Error(t *testing.T) {
	srv, handler, connector := newServerWithMocks(t)
	conn := newMockConn()
	params := &telemetryv1.LoRaParams{Sf: 7, Tx: 14, Bw: 125}

	connector.EXPECT().GetConn().Return(nil).AnyTimes()
	handler.EXPECT().
		ProcessInterfaceSettingChange(params).
		Times(1).
		Return(errors.New("ESP_NOT_CONNECTED"))

	srv.HandleSetSettings(conn, params)

	if written := conn.GetWrittenData(); !strings.Contains(written, "ERROR") {
		t.Errorf("при ошибке клиенту должен отправляться ERROR, записано: %q", written)
	}
}

func TestHandleEspConnection(t *testing.T) {
	srv, _, connector := newServerWithMocks(t)
	conn := newMockConn()

	connector.EXPECT().SetConn(conn).Times(1)
	connector.EXPECT().SetConnected(true).Times(1)

	srv.HandleEspConnection(conn)
}
