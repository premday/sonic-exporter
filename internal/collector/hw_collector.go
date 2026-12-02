package collector

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vinted/sonic-exporter/pkg/redis"
)

type hwCollector struct {
	hwPsuInfo                *prometheus.Desc
	hwPsuVoltageVolts        *prometheus.Desc
	hwPsuCurrentAmperes      *prometheus.Desc
	hwPsuPowerWatts          *prometheus.Desc
	hwPsuOperationalStatus   *prometheus.Desc
	hwPsuAvailableStatus     *prometheus.Desc
	hwPsuTemperatureCelsius  *prometheus.Desc
	hwFanRpm                 *prometheus.Desc
	hwFanOperationalStatus   *prometheus.Desc
	hwFanAvailableStatus     *prometheus.Desc
	hwChassisInfo            *prometheus.Desc
	scrapeDuration           *prometheus.Desc
	scrapeCollectorSuccess   *prometheus.Desc
	cachedMetrics            []prometheus.Metric
	lastScrapeTime           time.Time
	psuTempDiscoveryInterval time.Duration
	psuTempDiscoveryTime     time.Time
	psuTempSensorKeys        map[string][]string
	logger                   *slog.Logger
	metricFilter             MetricFilter
	mu                       sync.Mutex
}

const (
	hwPsuInfoMetricName               = "sonic_hw_psu_info"
	hwPsuVoltageVoltsMetricName       = "sonic_hw_psu_voltage_volts"
	hwPsuCurrentAmperesMetricName     = "sonic_hw_psu_current_amperes"
	hwPsuPowerWattsMetricName         = "sonic_hw_psu_power_watts"
	hwPsuOperationalStatusMetricName  = "sonic_hw_psu_operational_status"
	hwPsuAvailableStatusMetricName    = "sonic_hw_psu_available_status"
	hwPsuTemperatureCelsiusMetricName = "sonic_hw_psu_temperature_celsius"
	hwFanRpmMetricName                = "sonic_hw_fan_rpm"
	hwFanOperationalStatusMetricName  = "sonic_hw_fan_operational_status"
	hwFanAvailableStatusMetricName    = "sonic_hw_fan_available_status"
	hwChassisInfoMetricName           = "sonic_hw_chassis_info"
	hwScrapeDurationMetricName        = "sonic_hw_scrape_duration_seconds"
	hwCollectorSuccessMetricName      = "sonic_hw_collector_success"
)

var psuTempSensorKeyPattern = regexp.MustCompile(`^TEMPERATURE_INFO\|PSU[ _-]?([0-9]+)_TEMP_[0-9]+$`)

func NewHwCollector(logger *slog.Logger, metricFilter MetricFilter) *hwCollector {
	const (
		namespace = "sonic"
		subsystem = "hw"
	)

	return &hwCollector{
		hwPsuInfo: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_info"),
			"Non-numeric data about PSU, value is always 1", []string{"slot", "serial", "model_name", "model"}, nil),
		hwPsuVoltageVolts: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_voltage_volts"),
			"PSU voltage", []string{"slot"}, nil),
		hwPsuCurrentAmperes: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_current_amperes"),
			"PSU current", []string{"slot"}, nil),
		hwPsuPowerWatts: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_power_watts"),
			"PSU power", []string{"slot"}, nil),
		hwPsuOperationalStatus: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_operational_status"),
			"PSU operational status: 0(DOWN), 1(UP)", []string{"slot"}, nil),
		hwPsuAvailableStatus: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_available_status"),
			"PSU availability status: not plugged in - 0, plugged in - 1", []string{"slot"}, nil),
		hwPsuTemperatureCelsius: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "psu_temperature_celsius"),
			"PSU temperature", []string{"slot"}, nil),
		hwFanRpm: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "fan_rpm"),
			"Fan RPM", []string{"name", "slot"}, nil),
		hwFanOperationalStatus: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "fan_operational_status"),
			"Fan operational status: 0(DOWN), 1(UP)", []string{"name", "slot"}, nil),
		hwFanAvailableStatus: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "fan_available_status"),
			"Fan availability status: not plugged in - 0, plugged in - 1", []string{"name", "slot"}, nil),
		hwChassisInfo: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "chassis_info"),
			"Non-numeric data about chassis, value is always 1", []string{"name", "psu_num", "serial", "model"}, nil),
		scrapeDuration: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "scrape_duration_seconds"),
			"Time it took for prometheus to scrape sonic hw metrics", nil, nil),
		scrapeCollectorSuccess: prometheus.NewDesc(prometheus.BuildFQName(namespace, subsystem, "collector_success"),
			"Whether hw collector succeeded", nil, nil),
		logger:                   logger,
		metricFilter:             metricFilter,
		psuTempDiscoveryInterval: parseDurationEnv(logger, "PSU_TEMP_SENSOR_DISCOVERY_INTERVAL", 5*time.Minute),
	}
}

func (collector *hwCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- collector.hwPsuInfo
	ch <- collector.hwPsuVoltageVolts
	ch <- collector.hwPsuCurrentAmperes
	ch <- collector.hwPsuPowerWatts
	ch <- collector.hwPsuOperationalStatus
	ch <- collector.hwPsuAvailableStatus
	ch <- collector.hwPsuTemperatureCelsius
	ch <- collector.hwFanRpm
	ch <- collector.hwFanOperationalStatus
	ch <- collector.hwFanAvailableStatus
	ch <- collector.hwChassisInfo
	ch <- collector.scrapeDuration
	ch <- collector.scrapeCollectorSuccess
}

func (collector *hwCollector) Collect(ch chan<- prometheus.Metric) {
	const cacheDuration = 15 * time.Second

	scrapeSuccess := 1.0

	var ctx = context.Background()

	collector.mu.Lock()
	defer collector.mu.Unlock()

	if time.Since(collector.lastScrapeTime) < cacheDuration {
		// Return cached metrics without making redis calls
		collector.logger.Info("Returning hw metrics from cache")

		for _, metric := range collector.cachedMetrics {
			ch <- metric
		}
		return
	}

	err := collector.scrapeMetrics(ctx)
	if err != nil {
		scrapeSuccess = 0
		collector.logger.Error("Error scraping metrics", "error", err)
	}
	if collector.metricFilter.Enabled(hwCollectorSuccessMetricName) {
		collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
			collector.scrapeCollectorSuccess, prometheus.GaugeValue, scrapeSuccess,
		))
	}

	for _, cachedMetric := range collector.cachedMetrics {
		ch <- cachedMetric
	}
}

func (collector *hwCollector) scrapeMetrics(ctx context.Context) error {
	collector.logger.Info("Starting hw metric scrape")
	scrapeTime := time.Now()

	redisClient, err := redis.NewClient()
	if err != nil {
		return fmt.Errorf("redis client initialization failed: %w", err)
	}

	defer redisClient.Close()

	// Reset metrics
	collector.cachedMetrics = []prometheus.Metric{}

	err = collector.collectPsuInfo(ctx, redisClient)
	if err != nil {
		return fmt.Errorf("hw psu info collection failed: %w", err)
	}

	err = collector.collectFanInfo(ctx, redisClient)
	if err != nil {
		return fmt.Errorf("hw psu info collection failed: %w", err)
	}

	err = collector.collectChassisInfo(ctx, redisClient)
	if err != nil {
		return fmt.Errorf("hw chassis info collection failed: %w", err)
	}

	collector.logger.Info("Ending hw metric scrape")

	collector.lastScrapeTime = time.Now()
	if collector.metricFilter.Enabled(hwScrapeDurationMetricName) {
		collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
			collector.scrapeDuration, prometheus.GaugeValue, time.Since(scrapeTime).Seconds(),
		))
	}
	return nil
}

func (collector *hwCollector) collectPsuInfo(ctx context.Context, redisClient redis.Client) error {
	const psuKeyPattern string = "PSU_INFO|PSU*"

	psuKeys, err := redisClient.KeysFromDb(ctx, "STATE_DB", psuKeyPattern)
	if err != nil {
		return err
	}

	tempEnabled := collector.metricFilter.Enabled(hwPsuTemperatureCelsiusMetricName)
	var temps map[string]float64
	var missingTemps map[string]struct{}
	if tempEnabled {
		temps = make(map[string]float64)
		missingTemps = make(map[string]struct{})
	}

	for _, psuKey := range psuKeys {
		available_status := 0.0
		operational_status := 0.0
		psuId := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(strings.TrimPrefix(psuKey, "PSU_INFO|PSU")), "_-"))
		if psuId == "" {
			return fmt.Errorf("invalid PSU key %q: missing slot", psuKey)
		}

		data, err := redisClient.HgetAllFromDb(ctx, "STATE_DB", psuKey)
		if err != nil {
			return err
		}

		serial := data["serial"]
		modelName := data["name"]
		model := data["model"]

		if collector.metricFilter.Enabled(hwPsuInfoMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwPsuInfo, prometheus.GaugeValue, 1, psuId, serial, modelName, model,
			))
		}

		if strings.ToLower(data["status"]) == "true" {
			operational_status = 1.0
		}
		if collector.metricFilter.Enabled(hwPsuOperationalStatusMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwPsuOperationalStatus, prometheus.GaugeValue, operational_status, psuId,
			))
		}

		if strings.ToLower(data["presence"]) == "true" {
			available_status = 1.0
		}
		if collector.metricFilter.Enabled(hwPsuAvailableStatusMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwPsuAvailableStatus, prometheus.GaugeValue, available_status, psuId,
			))
		}

		// Electrical metrics are appended only if values can be parsed.
		volts, err := parsePsuFloat(data["voltage"])
		if err == nil {
			if collector.metricFilter.Enabled(hwPsuVoltageVoltsMetricName) {
				collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
					collector.hwPsuVoltageVolts, prometheus.GaugeValue, volts, psuId,
				))
			}
		}

		amperes, err := parsePsuFloat(data["current"])
		if err == nil {
			if collector.metricFilter.Enabled(hwPsuCurrentAmperesMetricName) {
				collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
					collector.hwPsuCurrentAmperes, prometheus.GaugeValue, amperes, psuId,
				))
			}
		}

		power, err := parsePsuFloat(data["power"])
		if err == nil {
			if collector.metricFilter.Enabled(hwPsuPowerWattsMetricName) {
				collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
					collector.hwPsuPowerWatts, prometheus.GaugeValue, power, psuId,
				))
			}
		}

		if tempEnabled {
			if temp, ok := parsePsuTemperature(data["temp"]); ok {
				temps[psuId] = temp
				delete(missingTemps, psuId)
			} else if _, hasDirectTemp := temps[psuId]; !hasDirectTemp {
				missingTemps[psuId] = struct{}{}
			}
		}
	}

	if len(missingTemps) > 0 {
		if err := collector.collectPsuFallbackTemperatures(ctx, redisClient, missingTemps, temps); err != nil {
			collector.logger.Warn("Failed to collect fallback PSU temperatures", "error", err)
		}
	}
	for slot, temp := range temps {
		collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
			collector.hwPsuTemperatureCelsius, prometheus.GaugeValue, temp, slot,
		))
	}

	return nil
}

func parsePsuTemperature(value string) (float64, bool) {
	temp, ok := parseCounterLike(value)
	return temp, ok && !math.IsNaN(temp) && !math.IsInf(temp, 0)
}

func (collector *hwCollector) collectPsuFallbackTemperatures(ctx context.Context, redisClient redis.Client, missingTemps map[string]struct{}, temps map[string]float64) error {
	if time.Since(collector.psuTempDiscoveryTime) >= collector.psuTempDiscoveryInterval {
		keys, err := redisClient.ScanKeysFromDb(ctx, "STATE_DB", "TEMPERATURE_INFO|PSU*", 100)
		if err != nil {
			return fmt.Errorf("discover PSU temperature sensors: %w", err)
		}

		sensorKeys := make(map[string][]string)
		seen := make(map[string]struct{}, len(keys))
		for _, key := range keys {
			if _, ok := seen[key]; ok {
				continue
			}
			if parts := psuTempSensorKeyPattern.FindStringSubmatch(key); parts != nil {
				slot := parts[1]
				sensorKeys[slot] = append(sensorKeys[slot], key)
				seen[key] = struct{}{}
			}
		}
		collector.psuTempSensorKeys = sensorKeys
		collector.psuTempDiscoveryTime = time.Now()
	}

	var keys []string
	for slot := range missingTemps {
		keys = append(keys, collector.psuTempSensorKeys[slot]...)
	}
	if len(keys) == 0 {
		return nil
	}

	readings, err := redisClient.HgetFieldFromKeys(ctx, "STATE_DB", "temperature", keys)
	if err != nil {
		return fmt.Errorf("read PSU temperature sensors: %w", err)
	}
	for slot := range missingTemps {
		for _, key := range collector.psuTempSensorKeys[slot] {
			temp, ok := parsePsuTemperature(readings[key])
			if current, found := temps[slot]; ok && (!found || temp > current) {
				temps[slot] = temp
			}
		}
	}

	return nil
}

func parsePsuFloat(value string) (float64, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "N/A") {
		return 0, fmt.Errorf("invalid PSU value: %q", value)
	}

	parsedValue, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid PSU value: %w", err)
	}

	return parsedValue, nil
}

func (collector *hwCollector) collectFanInfo(ctx context.Context, redisClient redis.Client) error {
	const fanKeyPattern string = "FAN_INFO|*"
	fanRegex := regexp.MustCompile(`(?i)FAN_INFO\|(PSU\d+|Fantray\d+)(\s|\-)(.+)`)

	fanKeys, err := redisClient.KeysFromDb(ctx, "STATE_DB", fanKeyPattern)
	if err != nil {
		return err
	}

	for _, fanKey := range fanKeys {
		// initialize default values
		available_status := 0.0
		operational_status := 0.0
		fanSlot := "0"
		fanName := strings.Split(fanKey, "|")[1]

		// try to parse fan slot and name from redis key
		if fanRegex.MatchString(fanKey) {
			fanSlot = fanRegex.FindStringSubmatch(fanKey)[1]
			fanName = fanRegex.FindStringSubmatch(fanKey)[3]
		}

		data, err := redisClient.HgetAllFromDb(ctx, "STATE_DB", fanKey)
		if err != nil {
			return err
		}

		// try to find fan slot name from data
		if value, ok := data["drawer_name"]; ok {
			if value != "N/A" {
				fanSlot = value
			}
		}

		if strings.ToLower(data["status"]) == "true" {
			operational_status = 1.0
		}
		if collector.metricFilter.Enabled(hwFanOperationalStatusMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwFanOperationalStatus, prometheus.GaugeValue, operational_status, fanName, fanSlot,
			))
		}

		if strings.ToLower(data["presence"]) == "true" {
			available_status = 1.0
		}
		if collector.metricFilter.Enabled(hwFanAvailableStatusMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwFanAvailableStatus, prometheus.GaugeValue, available_status, fanName, fanSlot,
			))
		}

		fanRpm, err := parseFloat(data["speed"])
		if err == nil {
			if collector.metricFilter.Enabled(hwFanRpmMetricName) {
				collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
					collector.hwFanRpm, prometheus.GaugeValue, fanRpm, fanName, fanSlot,
				))
			}
		}
	}

	return nil
}

func (collector *hwCollector) collectChassisInfo(ctx context.Context, redisClient redis.Client) error {
	const chassisKeyPattern string = "CHASSIS_INFO|*"

	chasisKeys, err := redisClient.KeysFromDb(ctx, "STATE_DB", chassisKeyPattern)
	if err != nil {
		return err
	}

	for _, chassisKey := range chasisKeys {
		chassisId := strings.Split(chassisKey, "|")[1]

		data, err := redisClient.HgetAllFromDb(ctx, "STATE_DB", chassisKey)
		if err != nil {
			return err
		}

		psuNum := data["psu_num"]
		serial := data["serial"]
		model := data["model"]

		if collector.metricFilter.Enabled(hwChassisInfoMetricName) {
			collector.cachedMetrics = append(collector.cachedMetrics, prometheus.MustNewConstMetric(
				collector.hwChassisInfo, prometheus.GaugeValue, 1, chassisId, psuNum, serial, model,
			))
		}
	}

	return nil
}
