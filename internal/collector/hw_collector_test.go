package collector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/common/promslog"
	"github.com/vinted/sonic-exporter/pkg/redis"
)

func TestHwCollectorScrapeMetrics_emitsSlotForPsuKeyForms(t *testing.T) {
	tests := []struct {
		name        string
		key         string
		wantSlot    string
		assertsSlot bool
		wantsError  bool
	}{
		{
			name:        "unspaced live key",
			key:         "PSU_INFO|PSU1",
			wantSlot:    "1",
			assertsSlot: true,
		},
		{
			name:        "spaced fixture key",
			key:         "PSU_INFO|PSU 1",
			wantSlot:    "1",
			assertsSlot: true,
		},
		{
			name:        "underscored live key",
			key:         "PSU_INFO|PSU_1",
			wantSlot:    "1",
			assertsSlot: true,
		},
		{
			name:        "hyphenated key",
			key:         "PSU_INFO|PSU-1",
			wantSlot:    "1",
			assertsSlot: true,
		},
		{
			name:        "unspaced slot two key",
			key:         "PSU_INFO|PSU2",
			wantSlot:    "2",
			assertsSlot: true,
		},
		{
			name:        "spaced slot two key",
			key:         "PSU_INFO|PSU 2",
			wantSlot:    "2",
			assertsSlot: true,
		},
		{
			name:        "underscored slot two key",
			key:         "PSU_INFO|PSU_2",
			wantSlot:    "2",
			assertsSlot: true,
		},
		{
			name:        "hyphenated slot two key",
			key:         "PSU_INFO|PSU-2",
			wantSlot:    "2",
			assertsSlot: true,
		},
		{
			name:       "empty suffix",
			key:        "PSU_INFO|PSU",
			wantsError: true,
		},
		{
			name:       "underscore separator only",
			key:        "PSU_INFO|PSU_",
			wantsError: true,
		},
		{
			name:       "hyphen separator only",
			key:        "PSU_INFO|PSU-",
			wantsError: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			server := miniredis.RunT(t)
			t.Setenv("REDIS_ADDRESS", server.Addr())
			ctx := context.Background()
			redisClient, err := redis.NewClient()
			if err != nil {
				t.Fatalf("failed to create Redis client: %v", err)
			}
			t.Cleanup(redisClient.Close)

			err = redisClient.HsetToDb(ctx, "STATE_DB", testCase.key, map[string]string{
				"presence": "true",
				"status":   "true",
				"model":    "PSU-AC",
				"serial":   "PSU-SERIAL-1",
				"name":     "PSU Model",
				"voltage":  "12.4",
				"current":  "5",
				"power":    "60",
				"temp":     "35",
			})
			if err != nil {
				t.Fatalf("failed to write PSU data: %v", err)
			}

			logger := promslog.New(&promslog.Config{})
			collector := NewHwCollector(logger, NewMetricFilter(logger))

			err = collector.scrapeMetrics(ctx)

			if testCase.wantsError {
				if err == nil {
					t.Fatalf("scrapeMetrics returned no error for PSU key %q", testCase.key)
				}
				if !strings.Contains(err.Error(), testCase.key) {
					t.Fatalf("scrapeMetrics error %q does not include PSU key %q", err, testCase.key)
				}
				if len(collector.cachedMetrics) != 0 {
					t.Fatalf("scrapeMetrics emitted metrics for malformed PSU key %q", testCase.key)
				}
				return
			}
			if err != nil {
				t.Fatalf("scrapeMetrics returned an error: %v", err)
			}
			if testCase.assertsSlot {
				for metricName, wantValue := range map[string]float64{
					hwPsuInfoMetricName:               1,
					hwPsuVoltageVoltsMetricName:       12.4,
					hwPsuCurrentAmperesMetricName:     5,
					hwPsuPowerWattsMetricName:         60,
					hwPsuOperationalStatusMetricName:  1,
					hwPsuAvailableStatusMetricName:    1,
					hwPsuTemperatureCelsiusMetricName: 35,
				} {
					if !metricWithLabelsExists(
						getMetricFamily(t, collector, metricName),
						map[string]string{"slot": testCase.wantSlot},
						wantValue,
					) {
						t.Fatalf("PSU key %q did not emit metric %q with slot %q", testCase.key, metricName, testCase.wantSlot)
					}
				}
			}
		})
	}
}

func TestHwCollectorPsuTemperatureFallback(t *testing.T) {
	server := miniredis.RunT(t)
	t.Setenv("REDIS_ADDRESS", server.Addr())
	t.Setenv("PSU_TEMP_SENSOR_DISCOVERY_INTERVAL", "2m")
	logger := promslog.New(&promslog.Config{})
	collector := NewHwCollector(logger, MetricFilter{})
	if collector.psuTempDiscoveryInterval != 2*time.Minute {
		t.Fatalf("discovery interval = %v, want 2m", collector.psuTempDiscoveryInterval)
	}
	db := server.DB(6)
	db.HSet("PSU_INFO|PSU_1", "temp", "NaN")
	db.HSet("PSU_INFO|PSU2", "temp", "0")
	db.HSet("PSU_INFO|PSU-12", "temp", "+Inf")
	db.HSet("PSU_INFO|PSU 4", "temp", "N/A")
	db.HSet("PSU_INFO|PSU5", "presence", "true")
	db.HSet("PSU_INFO|PSU6", "presence", "true")
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_1", "temperature", "-3")
	db.HSet("TEMPERATURE_INFO|PSU 1_TEMP_2", "temperature", "-2")
	db.HSet("TEMPERATURE_INFO|PSU-1_TEMP_3", "temperature", "-1", "maximum_temperature", "200")
	db.HSet("TEMPERATURE_INFO|PSU_1_TEMP_4", "temperature", "-4")
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_5", "maximum_temperature", "200")
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_6", "temperature", "NaN")
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_7_suffix", "temperature", "100")
	if err := db.Set("TEMPERATURE_INFO|PSU2_TEMP_1", "not a hash"); err != nil {
		t.Fatal(err)
	}
	db.HSet("TEMPERATURE_INFO|PSU_12_TEMP_1", "temperature", "12")
	db.HSet("TEMPERATURE_INFO|PSU 4_TEMP_1", "temperature", "0")
	db.HSet("TEMPERATURE_INFO|PSU5_TEMP_1", "temperature", "-Inf")
	db.HSet("TEMPERATURE_INFO|PSU99_TEMP_1", "temperature", "99")

	check := func(want map[string]float64) {
		t.Helper()
		family := getMetricFamily(t, collector, hwPsuTemperatureCelsiusMetricName)
		if got := len(family.GetMetric()); got != len(want) {
			t.Fatalf("got %d temperature metrics, want %d: %v", got, len(want), family)
		}
		for slot, temp := range want {
			if !metricWithLabelsExists(family, map[string]string{"slot": slot}, temp) {
				t.Errorf("missing temperature %v for slot %s: %v", temp, slot, family)
			}
		}
	}
	check(map[string]float64{"1": -1, "2": 0, "4": 0, "12": 12})

	db.HSet("TEMPERATURE_INFO|PSU-1_TEMP_3", "temperature", "10")
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_8", "temperature", "40")
	db.Del("TEMPERATURE_INFO|PSU1_TEMP_1")
	db.HSet("PSU_INFO|PSU99", "presence", "true")
	check(map[string]float64{"1": -1, "2": 0, "4": 0, "12": 12}) // Hardware cache.
	collector.lastScrapeTime = time.Time{}
	check(map[string]float64{"1": 10, "2": 0, "4": 0, "12": 12, "99": 99})

	collector.lastScrapeTime = time.Time{}
	collector.psuTempDiscoveryTime = time.Now().Add(-collector.psuTempDiscoveryInterval)
	check(map[string]float64{"1": 40, "2": 0, "4": 0, "12": 12, "99": 99})

	db.Del("TEMPERATURE_INFO|PSU1_TEMP_8")
	if err := db.Set("TEMPERATURE_INFO|PSU1_TEMP_8", "not a hash"); err != nil {
		t.Fatal(err)
	}
	collector.lastScrapeTime = time.Time{}
	family := getMetricFamily(t, collector, hwPsuTemperatureCelsiusMetricName)
	if len(family.GetMetric()) != 1 || !metricWithLabelsExists(family, map[string]string{"slot": "2"}, 0) {
		t.Fatalf("expected only direct temperatures after a pipeline error: %v", family)
	}
	if !metricWithLabelsExists(getMetricFamily(t, collector, hwPsuAvailableStatusMetricName), map[string]string{"slot": "6"}, 1) {
		t.Fatal("fallback error suppressed PSU availability metric")
	}
}

func TestHwCollectorPsuTemperatureDiscoverySkipsUnneededCalls(t *testing.T) {
	server := miniredis.RunT(t)
	t.Setenv("REDIS_ADDRESS", server.Addr())
	t.Setenv("PSU_TEMP_SENSOR_DISCOVERY_INTERVAL", "")
	db := server.DB(6)
	db.HSet("PSU_INFO|PSU1", "temp", "-1")
	ctx := context.Background()
	client, err := redis.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// Establish the connection before counting commands.
	if _, err := client.KeysFromDb(ctx, "STATE_DB", "PSU_INFO|PSU*"); err != nil {
		t.Fatal(err)
	}
	logger := promslog.New(&promslog.Config{})
	collector := NewHwCollector(logger, MetricFilter{})
	if collector.psuTempDiscoveryInterval != 5*time.Minute {
		t.Fatalf("discovery interval = %v, want 5m", collector.psuTempDiscoveryInterval)
	}
	check := func(wantCommands int) {
		t.Helper()
		collector.cachedMetrics = nil
		before := server.CommandCount()
		if err := collector.collectPsuInfo(ctx, client); err != nil {
			t.Fatal(err)
		}
		if got := server.CommandCount() - before; got != wantCommands {
			t.Fatalf("issued %d Redis commands, want %d", got, wantCommands)
		}
	}
	check(2) // Direct temperature: KEYS and HGETALL only.
	db.HSet("PSU_INFO|PSU1", "temp", "invalid")
	t.Setenv("SONIC_DISABLED_METRICS", hwPsuTemperatureCelsiusMetricName)
	collector.metricFilter = NewMetricFilter(logger)
	check(2) // Filtered temperature: no fallback calls.
	collector.metricFilter = MetricFilter{}
	check(3) // First fallback: one SCAN, no HGET.
	db.HSet("TEMPERATURE_INFO|PSU1_TEMP_1", "temperature", "42")
	check(2) // Cache the empty result even after a new sensor appears.
	collector.psuTempDiscoveryTime = time.Now().Add(-collector.psuTempDiscoveryInterval)
	if err := collector.collectPsuInfo(ctx, client); err != nil {
		t.Fatal(err)
	}
	if len(collector.psuTempSensorKeys["1"]) != 1 {
		t.Fatal("expired empty discovery did not discover the new sensor")
	}
}
