// Package configuration loads and validates the service configuration.
package configuration

import (
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"fmt"
	"os"
	"path/filepath"

	"github.com/creasty/defaults"
	"github.com/kelseyhightower/envconfig"
	"gopkg.in/yaml.v3"
)

// Services that can load a configuration.
const (
	APIGW  = "apigw"
	Sealer = "sealer"
)

type envVars struct {
	EduSealConfigYAML string `envconfig:"EDUSEAL_CONFIG_YAML" required:"true"`
}

// New reads the file named by EDUSEAL_CONFIG_YAML and validates the common section and the section of service.
func New(service string, log *logger.Log) (*model.Cfg, error) {
	log.Info("Read environmental variable")

	env := envVars{}
	if err := envconfig.Process("", &env); err != nil {
		return nil, err
	}

	path := filepath.Clean(env.EduSealConfigYAML)

	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	if info.IsDir() {
		return nil, helpers.ErrConfigIsFolder
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Defaults go in first and the file is decoded over them. A field missing from the file keeps
	// its default, also inside a section that is only partly set, and a zero in the file stays zero.
	cfg := &model.Cfg{}
	if err := defaults.Set(cfg); err != nil {
		return nil, err
	}

	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, err
	}

	if err := validate(cfg, service); err != nil {
		return nil, err
	}

	return cfg, nil
}

func validate(cfg *model.Cfg, service string) error {
	if err := helpers.Check(&cfg.Common); err != nil {
		return err
	}

	switch service {
	case APIGW:
		return helpers.Check(&cfg.APIGW)
	case Sealer:
		return helpers.Check(&cfg.Sealer)
	default:
		return fmt.Errorf("%w: %q", helpers.ErrUnknownService, service)
	}
}
