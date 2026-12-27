package unit

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	telemetryv1 "github.com/sou1burn/GsmLoraServer/api/proto/telemetry/v1"
	"github.com/sou1burn/GsmLoraServer/internal/handlers"
)

func TestClientCommandRoundTrip(t *testing.T) {
	start := time.Date(2026, 11, 20, 10, 30, 0, 0, time.UTC)
	cases := []struct {
		name string
		wire string
		want *telemetryv1.ClientCommand
	}{
		{
			name: "SET_SETTINGS",
			wire: "SET_SETTINGS: SF=9, TX=20.5, BW=125",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_SetSettings{
				SetSettings: &telemetryv1.SetSettings{Params: &telemetryv1.LoRaParams{Sf: 9, Tx: 20.5, Bw: 125}},
			}},
		},
		{
			name: "START_MEASUREMENT",
			wire: "START_MEASUREMENT: 42",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_StartMeasurement{
				StartMeasurement: &telemetryv1.StartMeasurement{SessionId: 42},
			}},
		},
		{
			name: "START_MEASUREMENT zero means last session",
			wire: "START_MEASUREMENT: 0",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_StartMeasurement{
				StartMeasurement: &telemetryv1.StartMeasurement{SessionId: 0},
			}},
		},
		{
			name: "GET_MEASUREMENT_SESSIONS",
			wire: "GET_MEASUREMENT_SESSIONS",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_GetMeasurementSessions{
				GetMeasurementSessions: &telemetryv1.GetMeasurementSessions{},
			}},
		},
		{
			name: "ADD_SESSION",
			wire: "ADD_SESSION: [7, test, " + start.Format(time.RFC3339Nano) + ", " +
				start.Add(time.Hour).Format(time.RFC3339Nano) + ", 10]",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_AddSession{
				AddSession: &telemetryv1.AddSession{
					Id:        7,
					Name:      "test",
					StartTime: timestamppb.New(start),
					EndTime:   timestamppb.New(start.Add(time.Hour)),
					Count:     10,
				},
			}},
		},
		{
			name: "REMOVE_SESSION",
			wire: "REMOVE_SESSION: 7",
			want: &telemetryv1.ClientCommand{Payload: &telemetryv1.ClientCommand_RemoveSession{
				RemoveSession: &telemetryv1.RemoveSession{SessionId: 7},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := handlers.ParseClientMessage(tc.wire)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.wire, err)
			}

			cmd, err := handlers.ToClientCommand(parsed)
			if err != nil {
				t.Fatalf("ToClientCommand: %v", err)
			}
			if !proto.Equal(cmd, tc.want) {
				t.Fatalf("envelope mismatch\ngot  %v\nwant %v", cmd, tc.want)
			}

			raw, err := proto.Marshal(cmd)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var wire telemetryv1.ClientCommand
			if err := proto.Unmarshal(raw, &wire); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !proto.Equal(&wire, tc.want) {
				t.Fatalf("envelope changed after marshal\ngot  %v\nwant %v", &wire, tc.want)
			}

			back, err := handlers.FromClientCommand(&wire)
			if err != nil {
				t.Fatalf("FromClientCommand: %v", err)
			}
			if back.Type() != parsed.Type() {
				t.Fatalf("type: got %s, want %s", back.Type(), parsed.Type())
			}
			assertSameWrapper(t, back, parsed)
		})
	}
}

func assertSameWrapper(t *testing.T, got, want handlers.Message) {
	t.Helper()

	switch g := got.(type) {
	case handlers.SetSettingsMessage:
		w, ok := want.(handlers.SetSettingsMessage)
		if !ok || !proto.Equal(g.Params, w.Params) {
			t.Errorf("got %+v, want %+v", g, w)
		}
	case handlers.StartMeasurementMessage:
		w, ok := want.(handlers.StartMeasurementMessage)
		if !ok || g.SessionId != w.SessionId {
			t.Errorf("got %+v, want %+v", g, w)
		}
	case handlers.GetMeasurementSessionsMessage:
		if _, ok := want.(handlers.GetMeasurementSessionsMessage); !ok {
			t.Errorf("got %T, want %T", got, want)
		}
	case handlers.AddSessionMessage:
		w, ok := want.(handlers.AddSessionMessage)
		if !ok || !proto.Equal(g.Command, w.Command) {
			t.Errorf("got %+v, want %+v", g, w)
		}
	case handlers.RemoveSessionMessage:
		w, ok := want.(handlers.RemoveSessionMessage)
		if !ok || g.SessionId != w.SessionId {
			t.Errorf("got %+v, want %+v", g, w)
		}
	default:
		t.Errorf("unexpected wrapper %T", got)
	}
}

func TestClientCommandMapperErrors(t *testing.T) {
	if _, err := handlers.ToClientCommand(handlers.UnknownMessage{}); err == nil {
		t.Error("UnknownMessage: want error")
	}
	if _, err := handlers.ToClientCommand(handlers.EspMessage{}); err == nil {
		t.Error("ESP-side message: want error")
	}
	if _, err := handlers.FromClientCommand(&telemetryv1.ClientCommand{}); err == nil {
		t.Error("empty payload: want error")
	}
}
