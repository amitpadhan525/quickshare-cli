package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/amitpadhan525/quickshare-cli/internal/config"
)

func runConfigCmd(args []string, cfgPathOverride string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()

	sub := "show"
	if len(rest) > 0 {
		sub = strings.ToLower(rest[0])
	}

	switch sub {
	case "path":
		_, path, err := config.LoadOrCreate(cfgPathOverride)
		if err != nil {
			return err
		}
		fmt.Println(path)
		return nil

	case "init", "reset":
		path := config.ExpandHome(cfgPathOverride)
		if strings.TrimSpace(path) == "" {
			var err error
			path, err = config.DefaultPath()
			if err != nil {
				return err
			}
		}
		def := config.Default()
		if err := config.Save(path, def); err != nil {
			return err
		}
		fmt.Printf("Saved default configuration to %s\n", path)
		return printConfigJSON(def)

	case "show":
		cfg, path, err := config.LoadOrCreate(cfgPathOverride)
		if err != nil {
			return err
		}
		fmt.Printf("Config file: %s\n", path)
		return printConfigJSON(cfg)

	case "set":
		if len(rest) < 3 {
			return errors.New("usage: quickshare config set <key> <value>")
		}
		cfg, path, err := config.LoadOrCreate(cfgPathOverride)
		if err != nil {
			return err
		}
		key := rest[1]
		val := strings.Join(rest[2:], " ")
		if err := cfg.Set(key, val); err != nil {
			return err
		}
		if err := config.Save(path, cfg); err != nil {
			return err
		}
		fmt.Printf("Updated %s in %s\n", key, path)
		return nil

	default:
		return fmt.Errorf("unknown config subcommand %q (use show, path, init, or set <key> <value>)", sub)
	}
}

func printConfigJSON(cfg config.Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}
