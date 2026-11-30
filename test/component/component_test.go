package component

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"

	"github.com/sou1burn/GsmLoraServer/cmd/app"
	"github.com/sou1burn/GsmLoraServer/cmd/server"
	"github.com/sou1burn/GsmLoraServer/configs"
	"github.com/sou1burn/GsmLoraServer/internal/esp"
	"github.com/sou1burn/GsmLoraServer/internal/service"
)

const timeout = 3 * time.Second

var cfg *configs.Config

func TestMain(m *testing.M) {
	_ = godotenv.Load("../../db.env")
	cfg = configs.LoadConfig()
	if err := pingDB(cfg); err != nil {
		if os.Getenv("CI") != "" {
			fmt.Fprintln(os.Stderr, "component tests: postgres unavailable:", err)
			os.Exit(1)
		}
		fmt.Println("component tests skipped: postgres unavailable, run `make up`:", err)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func pingDB(cfg *configs.Config) error {
	dsn := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.DbUser, cfg.DbPassword),
		Host:   net.JoinHostPort(cfg.DbHost, cfg.DbPort),
		Path:   cfg.DbName,
	}
	db, err := sql.Open("pgx", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return db.PingContext(ctx)
}

type pipeline struct {
	t    *testing.T
	addr string
	svc  *service.DataService
	db   *sql.DB
}

func start(t *testing.T) *pipeline {
	t.Helper()

	a := app.New()
	connector := esp.NewESPConnector()
	a.EspConnector = connector
	a.InitService(connector)
	if err := a.InitDB(cfg); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if _, err := a.DB.Exec("TRUNCATE packets, sessions"); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := server.NewServer(a.DataService, connector)
	a.DataService.StartProcessing(ctx)
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		srv.Shutdown()
	})

	return &pipeline{t: t, addr: ln.Addr().String(), svc: a.DataService, db: a.DB}
}

func (p *pipeline) waitRows(query string, want int) {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var got int
		err := p.db.QueryRow(query).Scan(&got)
		if err == nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: want %d, got %d (%v)", query, want, got, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type peer struct {
	t    *testing.T
	name string
	conn net.Conn
	in   *bufio.Reader
}

func (p *pipeline) dial(name string) *peer {
	p.t.Helper()
	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		p.t.Fatalf("dial %s: %v", name, err)
	}
	p.t.Cleanup(func() { _ = conn.Close() })
	return &peer{t: p.t, name: name, conn: conn, in: bufio.NewReader(conn)}
}

func (p *pipeline) connectESP() *peer {
	p.t.Helper()
	espPeer := p.dial("esp")
	espPeer.send("IDENTIFY")
	return espPeer
}

func (p *peer) send(line string) {
	p.t.Helper()
	if _, err := fmt.Fprintln(p.conn, line); err != nil {
		p.t.Fatalf("%s: send %q: %v", p.name, line, err)
	}
}

func (p *peer) expect(want string) {
	p.t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		_ = p.conn.SetReadDeadline(deadline)
		line, err := p.in.ReadString('\n')
		if err != nil {
			p.t.Fatalf("%s: waiting for %q, last got %q: %v", p.name, want, last, err)
		}
		last = line
		if strings.Contains(line, want) {
			return
		}
	}
}

func measurement(id, num int) string {
	return fmt.Sprintf(`MEASUREMENT: {"id":%d,"packet_number":%d,"rssi":%d,"snr":8.2,`+
		`"coordinate":{"latitude":"48.1173","longitude":"11.5167"},"hdop":0.9}`, id, num, -100+num)
}

func TestESPIdentifyBroadcastsMasterStatus(t *testing.T) {
	p := start(t)
	client := p.dial("client")
	client.send("GET_MEASUREMENT_SESSIONS")
	client.expect("SESSIONS: ")

	p.connectESP()

	client.expect("MASTER_STATUS CONNECTED")
}

func TestSessionsCRUDWithoutESP(t *testing.T) {
	p := start(t)
	client := p.dial("client")

	client.send("ADD_SESSION: [7, road, 2023-01-01T00:00:00Z, 2023-01-01T01:00:00Z, 10]")
	p.waitRows("SELECT count(*) FROM sessions", 1)

	client.send("GET_MEASUREMENT_SESSIONS")
	client.expect("SESSIONS: [7, road, 2023-01-01 03:00:00 +0300 MSK, 2023-01-01 04:00:00 +0300 MSK, 10, -]")

	client.send("REMOVE_SESSION: 7")
	p.waitRows("SELECT count(*) FROM sessions", 0)
}

func TestSessionTimeSurvivesStorage(t *testing.T) {
	p := start(t)
	client := p.dial("client")

	client.send("ADD_SESSION: [8, night, 2023-01-01T00:15:30.123456+03:00, 2023-01-01T01:00:00Z, 10]")
	p.waitRows("SELECT count(*) FROM sessions", 1)

	var stored string
	if err := p.db.QueryRow("SELECT start_time::text FROM sessions WHERE id = 8").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "2022-12-31 21:15:30.123456" {
		t.Errorf("в БД лежит %q, ожидали UTC", stored)
	}

	client.send("GET_MEASUREMENT_SESSIONS")
	client.expect("SESSIONS: [8, night, 2023-01-01 00:15:30.123456 +0300 MSK, 2023-01-01 04:00:00 +0300 MSK, 10, -]")
}

func TestPacketTimeSurvivesStorage(t *testing.T) {
	p := start(t)
	espPeer := p.connectESP()
	client := p.dial("client")

	client.send("ADD_SESSION: [1, route, 2023-01-01T00:00:00Z, 2023-01-01T01:00:00Z, 0]")
	p.waitRows("SELECT count(*) FROM sessions", 1)
	client.send("START_MEASUREMENT: 1")
	espPeer.expect("START_MEASUREMENT SESSION_ID=1")

	for num := 1; num <= 10; num++ {
		espPeer.send(fmt.Sprintf(`MEASUREMENT: {"id":1,"packet_number":%d,"rssi":%d,"snr":8.2,`+
			`"coordinate":{"latitude":"48.1173","longitude":"11.5167"},"hdop":0.9,`+
			`"timestamp":"2023-01-01T00:00:00.123456+03:00"}`, num, -100+num))
	}
	p.waitRows("SELECT count(*) FROM packets WHERE session_id = 1 AND measurement_id = 1", 10)

	var stored string
	if err := p.db.QueryRow("SELECT timestamp FROM packets WHERE session_id = 1 LIMIT 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "2022-12-31 21:00:00.123456 +0000 UTC" {
		t.Errorf("в БД лежит %q", stored)
	}

	want := "MEASUREMENT: [2022-12-31 21:00:00.123456 +0000 UTC, -94.500000, 8.200000, 0.900000, 48.117300, 11.516700]"
	client.expect(want)

	client.send("START_MEASUREMENT: 1")
	espPeer.expect("START_MEASUREMENT SESSION_ID=1")
	client.expect(want)
}

func TestPendingCommandsSentWhenESPConnects(t *testing.T) {
	p := start(t)
	client := p.dial("client")

	client.send("SET_SETTINGS: SF=7, TX=14, BW=125")
	client.send("START_MEASUREMENT: 5")
	client.send("GET_MEASUREMENT_SESSIONS")
	client.expect("SESSIONS: ")

	espPeer := p.connectESP()
	client.expect("MASTER_STATUS CONNECTED")
	p.svc.PendingTick()

	espPeer.expect("SET_SETTINGS: SF=7.0, TX=14.0, BW=125.0")
	espPeer.expect("START_MEASUREMENT SESSION_ID=5")
}

func TestFullMeasurementFlow(t *testing.T) {
	p := start(t)
	espPeer := p.connectESP()
	client := p.dial("client")

	client.send("ADD_SESSION: [1, route, 2023-01-01T00:00:00Z, 2023-01-01T01:00:00Z, 0]")
	p.waitRows("SELECT count(*) FROM sessions", 1)

	client.send("SET_SETTINGS: SF=7, TX=14, BW=125")
	espPeer.expect("SET_SETTINGS: SF=7.0, TX=14.0, BW=125.0")

	client.send("START_MEASUREMENT: 1")
	espPeer.expect("START_MEASUREMENT SESSION_ID=1")

	espPeer.send("ACK: SSET SF7,BW125,TX14")
	client.expect("SETTINGS_ACK: SF: 7.000000, BW: 125.000000, TX: 14.000000")
	p.waitRows("SELECT count(*) FROM sessions WHERE id = 1 AND sf = 7 AND bw = 125 AND tx = 14", 1)

	for num := 1; num <= 10; num++ {
		espPeer.send(measurement(1, num))
	}
	p.waitRows("SELECT count(*) FROM packets WHERE session_id = 1 AND measurement_id = 1", 10)
	p.waitRows("SELECT count(*) FROM sessions WHERE id = 1 AND count = 1", 1)
	client.expect("-94.500000, ")

	client.send("GET_MEASUREMENT_SESSIONS")
	client.expect("SESSIONS: [1, route, 2023-01-01 03:00:00 +0300 MSK, 2023-01-01 04:00:00 +0300 MSK, 1, 7.000000, 125.000000, 14.000000]")

	espPeer.send("ACK: SSET SF7,BW125,TX14")
	client.expect("ALREADY_SET")

	client.send("REMOVE_SESSION: 1")
	p.waitRows("SELECT count(*) FROM packets", 0)
}

func TestUnknownCommandGetsError(t *testing.T) {
	p := start(t)
	client := p.dial("client")

	client.send("FOO")
	client.expect("ERROR: unknown command: FOO")
}

func TestPacketsDropped(t *testing.T) {
	p := start(t)
	espPeer := p.connectESP()

	espPeer.send(measurement(1, 1))
	espPeer.send("START_MEASUREMENT: 1")
	espPeer.expect("START_MEASUREMENT SESSION_ID=1")
	espPeer.send(measurement(1, 11))

	time.Sleep(300 * time.Millisecond)
	for _, q := range []string{"SELECT count(*) FROM packets", "SELECT count(*) FROM sessions"} {
		var got int
		if err := p.db.QueryRow(q).Scan(&got); err != nil || got != 0 {
			t.Errorf("%s = %d (%v), want 0", q, got, err)
		}
	}
}
