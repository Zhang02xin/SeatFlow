package observability

import "github.com/prometheus/client_golang/prometheus"

const ObserverSocket = "/run/seatflow-observer/gateway.sock"

// Snapshot 只转换现有计数器和不可变的后台快照。
type Snapshot func(emit Emitter)

type Emitter struct{ ch chan<- prometheus.Metric }

func (s Snapshot) Describe(chan<- *prometheus.Desc)    {}
func (s Snapshot) Collect(ch chan<- prometheus.Metric) { s(Emitter{ch}) }

func (e Emitter) value(name, help string, kind prometheus.ValueType, value float64, names, labels []string) {
	e.ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("seatflow_"+name, help, names, nil), kind, value, labels...)
}

func (e Emitter) Gauges(name, help, key string, values map[string]float64) {
	for label, value := range values {
		e.value(name, help, prometheus.GaugeValue, value, []string{key}, []string{label})
	}
}

func (e Emitter) Gauge(name, help string, value float64) {
	e.value(name, help, prometheus.GaugeValue, value, nil, nil)
}

func (e Emitter) Counts(name, help, group, label string, values map[string]uint64) {
	for event, count := range values {
		names, labels := []string{"event"}, []string{event}
		if group != "" {
			names, labels = append(names, group), append(labels, label)
		}
		e.value(name, help, prometheus.CounterValue, float64(count), names, labels)
	}
}

// Histogram 将原有非累积桶转换为 Prometheus 累积桶，并转换到秒。
func (e Emitter) Histogram(name, help string, bounds, counts []uint64, sumSeconds, units float64, names, labels []string) {
	buckets := make(map[float64]uint64, len(bounds))
	var total uint64
	for i, count := range counts {
		total += count
		if i < len(bounds) {
			buckets[float64(bounds[i])/units] = total
		}
	}
	e.ch <- prometheus.MustNewConstHistogram(prometheus.NewDesc("seatflow_"+name, help, names, nil), total, sumSeconds, buckets, labels...)
}

func (e Emitter) GroupGauge(name, help, key, label string, value float64) {
	e.value(name, help, prometheus.GaugeValue, value, []string{key}, []string{label})
}

func (e Emitter) Counter(name, help string, value float64) {
	e.value(name, help, prometheus.CounterValue, value, nil, nil)
}

func (e Emitter) LabeledGauge(name, help string, keys, labels []string, value float64) {
	e.value(name, help, prometheus.GaugeValue, value, keys, labels)
}
