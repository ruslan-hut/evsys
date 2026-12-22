package main

import (
	"errors"
	"evsys/internal"
	"evsys/internal/config"
	"evsys/metrics/listen"
	"evsys/server"
	"evsys/stationauth"
	"flag"
	"log"
	"os"
	_ "time/tzdata"
)

func main() {

	configPath := flag.String("conf", "config.yml", "path to config file")
	setPassword := flag.String("set-station-password", "", "charge point id: store the password read from stdin and exit")
	flag.Parse()
	log.Println("using config file: " + *configPath)

	conf, err := config.GetConfig(configPath)
	if err != nil {
		log.Fatalf("loading configuration failed: %s", err)
	}
	// asked by presence, not by value: an empty id from an unset shell variable must fail, not
	// start a second server next to the running one
	setPasswordGiven := false
	flag.Visit(func(f *flag.Flag) { setPasswordGiven = setPasswordGiven || f.Name == "set-station-password" })
	if setPasswordGiven {
		if err = setStationPassword(conf, *setPassword); err != nil {
			log.Fatalf("setting station password failed: %s", err)
		}
		log.Println("password is stored for " + *setPassword)
		return
	}
	if conf.IsDebug {
		log.Println("debug mode is enabled")
	}

	if conf.Metrics.Enabled {
		go func() {
			err = listen.Listen(conf)
			if err != nil {
				log.Println("metrics server failed", err)
			}
		}()
	} else {
		log.Println("metrics server is disabled")
	}

	centralSystem, err := server.NewCentralSystem(conf)
	if err != nil {
		log.Fatalf("central system initialization failed: %s", err)
	}
	centralSystem.EnableVersionAwareRouting()
	centralSystem.Start()

}

// setStationPassword stores the hash of a password read from stdin; an argument would be visible
// in ps and in the shell history. It starts no server and runs no migrations.
func setStationPassword(conf *config.Config, chargePointId string) error {
	database, err := internal.NewMongoClient(conf)
	if err != nil {
		return err
	}
	if database == nil {
		return errors.New("mongo is disabled in the config")
	}
	return stationauth.SetPassword(database, chargePointId, os.Stdin)
}
