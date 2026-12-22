package config

import (
	"fmt"
	"github.com/ilyakaznacheev/cleanenv"
	"sync"
)

type Config struct {
	IsDebug          bool   `yaml:"is_debug" env-default:"false"`
	TimeZone         string `yaml:"time_zone" env-default:"Europe/Madrid"`
	AcceptUnknownTag bool   `yaml:"accept_unknown_tag" env-default:"false"`
	AcceptUnknownChp bool   `yaml:"accept_unknown_chp" env-default:"false"`
	// MeterValueSampleInterval, in seconds, is re-asserted on every BootNotification via
	// ChangeConfiguration. A charger that reboots with its interval reset to 0 stops sending
	// meter values on its own; pushing this keeps that from silently starving the sweep. 0
	// disables the push and leaves the charger's own configuration untouched.
	MeterValueSampleInterval int `yaml:"meter_value_sample_interval" env-default:"0"`
	// MeterValuesMeasurands lists the measurands the central system needs a charge point to
	// include in periodic MeterValues, on top of whatever it already reports. Voltage and
	// current are what separate a session limited by the load balancer from one limited by
	// the hardware or the car, but a charger's default sample list is often just the energy
	// register - so these are unioned into MeterValuesSampledData on every boot. Empty leaves
	// the charger's own configuration untouched.
	MeterValuesMeasurands []string `yaml:"meter_values_measurands"`
	Listen                struct {
		Type     string `yaml:"type" env-default:"port"`
		BindIP   string `yaml:"bind_ip" env-default:"0.0.0.0"`
		Port     string `yaml:"port" env-default:"5000"`
		TLS      bool   `yaml:"tls_enabled" env-default:"false"`
		CertFile string `yaml:"cert_file" env-default:""`
		KeyFile  string `yaml:"key_file" env-default:""`
	}
	// StationAuth checks the password a charge point connects with. "off" checks nothing, "log"
	// reports the outcome to the sys log and refuses nobody (P-274).
	StationAuth struct {
		Mode string `yaml:"mode" env-default:"off"`
	} `yaml:"station_auth"`
	Api struct {
		BindIP   string `yaml:"bind_ip" env-default:"0.0.0.0"`
		Port     string `yaml:"port" env-default:"5001"`
		TLS      bool   `yaml:"tls_enabled" env-default:"false"`
		CertFile string `yaml:"cert_file" env-default:""`
		KeyFile  string `yaml:"key_file" env-default:""`
	}
	Metrics struct {
		Enabled bool   `yaml:"enabled" env-default:"false"`
		BindIP  string `yaml:"bind_ip" env-default:"127.0.0.1"`
		Port    string `yaml:"port" env-default:"5003"`
	}
	Mongo struct {
		Enabled  bool   `yaml:"enabled" env-default:"false"`
		Host     string `yaml:"host" env-default:"127.0.0.1"`
		Port     string `yaml:"port" env-default:"27017"`
		User     string `yaml:"user" env-default:""`
		Password string `yaml:"password" env-default:""`
		Database string `yaml:"database" env-default:"evsys"`
	}
	Ocpi struct {
		Enabled bool   `yaml:"enabled" env-default:"false"`
		Url     string `yaml:"url" env-default:""`
		Token   string `yaml:"token" env-default:""`
		// DisableEvents stops the direct status and transaction POSTs to the OCPI
		// service once it receives them as webhooks; authorization stays on the client.
		// Negative on purpose: cleanenv applies env-default over an explicit false.
		DisableEvents bool `yaml:"disable_events" env-default:"false"`
	}
	// Webhooks gates the event webhook subsystem; recipients themselves live in the
	// webhook_subscribers collection, so enabling this requires Mongo.
	Webhooks struct {
		Enabled bool `yaml:"enabled" env-default:"false"`
	}
	Telegram struct {
		Enabled bool   `yaml:"enabled" env-default:"false"`
		ApiKey  string `yaml:"telegram_api_key" env-default:""`
		// InviteCode is what /start must carry to subscribe. Empty closes registration.
		InviteCode string `yaml:"telegram_invite_code" env-default:""`
	}
	// SitePower turns on the dynamic site limit for individual locations: the
	// balancer reads the site's battery, PV and grid meter from gok-cs and shares
	// what the grid connection has left between the sessions. A location not
	// listed here, or listed with enabled false, keeps the fixed power slots.
	SitePower []SitePower `yaml:"site_power"`
}

// SitePower is the dynamic limit configuration of one location. Zero numeric
// fields take the defaults in power.DefaultSiteParams; cleanenv does not apply
// env-default inside slices, so the defaults live in code.
type SitePower struct {
	LocationId string `yaml:"location_id"`
	Enabled    bool   `yaml:"enabled"`
	// GokUrl is the gok-cs base URL; the balancer calls GET <url>/api/site-power.
	GokUrl string `yaml:"gok_url"`
	// GokToken is sent as "Authorization: Token <secret>". Config only, never in the repo.
	GokToken string `yaml:"gok_token"`
	AgentId  string `yaml:"agent_id"`
	Battery  string `yaml:"battery"`

	GridLimitKw    float64 `yaml:"grid_limit_kw"`    // contracted grid limit, 99
	MarginKw       float64 `yaml:"margin_kw"`        // kept free below the grid limit, 4
	SocFloor       float64 `yaml:"soc_floor"`        // %, no discharge is counted below it, 8
	HorizonMin     float64 `yaml:"horizon_min"`      // energy above the floor is spread over it, 60
	CapacityKwh    float64 `yaml:"capacity_kwh"`     // battery capacity, 430
	MaxDischargeKw float64 `yaml:"max_discharge_kw"` // battery inverter ceiling, 280
	KwPerAmp       float64 `yaml:"kw_per_amp"`       // 0.693
	// KwPerAmpBound: kW per ampere a car takes when held by its limit, for
	// telling a held session from one that takes less by choice, 0.62 (P-198).
	KwPerAmpBound float64 `yaml:"kw_per_amp_bound"`
	// TrialUpAfterS: a session below its fair share this many seconds, with
	// room in the budget, gets its share on trial, at most once per period,
	// 300 (P-198).
	TrialUpAfterS int `yaml:"trial_up_after_s"`
	MinAmps       int `yaml:"min_amps"`   // per session, 10
	MaxAmps       int `yaml:"max_amps"`   // per session, 150
	IntervalS     int `yaml:"interval_s"` // recalculation period, 30
	PollS         int `yaml:"poll_s"`     // gok-cs poll period, 10
	// GateChargeHoldS: the battery charging while the site imports blocks the
	// discharge only after this many seconds in a row, 90 (P-166).
	GateChargeHoldS int `yaml:"gate_charge_hold_s"`
	// GateAlertDelayS: the "discharge not allowed" alert goes out only once the
	// block is this many seconds old, 180 (P-166).
	GateAlertDelayS int `yaml:"gate_alert_delay_s"`
}

var instance *Config
var once sync.Once

func GetConfig(path *string) (*Config, error) {
	var err error
	once.Do(func() {
		instance = &Config{}
		if err = cleanenv.ReadConfig(*path, instance); err != nil {
			desc, _ := cleanenv.GetDescription(instance, nil)
			err = fmt.Errorf("%s; %s", err, desc)
			instance = nil
		}
	})
	return instance, err
}
