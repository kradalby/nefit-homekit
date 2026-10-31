package nefit

import (
	"github.com/kradalby/nefit-go/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	temperature = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "nefit_temperature_celsius",
		Help: "Temperature reported by the thermostat.",
	}, []string{"sensor"})
	boilerState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "nefit_boiler_state",
		Help: "1 for what the boiler is doing now, as the thermostat words it.",
	}, []string{"state"})
)

// recordStatus uses only what a status read already returns: outdoor and supply
// temperature cost extra requests against a backend that pushes back.
func recordStatus(status types.Status) {
	temperature.WithLabelValues("indoor").Set(status.InHouseTemp)
	temperature.WithLabelValues("setpoint").Set(status.TempSetpoint)

	boilerState.Reset()
	boilerState.WithLabelValues(status.BoilerIndicator).Set(1)
}
