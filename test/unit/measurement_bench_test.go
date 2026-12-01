package unit

import (
	"testing"

	"github.com/sou1burn/GsmLoraServer/internal/handlers"
)

const benchMeasurement = `MEASUREMENT: {"id":1,"packet_number":3,"rssi":-75.5,"snr":8.2,` +
	`"coordinate":{"latitude":"48.1173","longitude":"11.5167"},"hdop":0.9,` +
	`"timestamp":"2023-01-01T00:00:00.123Z"}`

func BenchmarkParseMeasurement(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := handlers.ParseIncomingMeasurement(benchMeasurement); err != nil {
			b.Fatal(err)
		}
	}
}
