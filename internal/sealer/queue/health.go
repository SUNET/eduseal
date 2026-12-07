package queue

import (
	"errors"
	"os"
)

const healthcheckPath = "/tmp/healthcheck"

// setHealthy creates the container healthcheck file when healthy and removes it otherwise.
func setHealthy(healthy bool) error {
	if !healthy {
		if err := os.Remove(healthcheckPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	}

	file, err := os.OpenFile(healthcheckPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	return file.Close()
}

func (s *Service) markHealth(healthy bool) {
	if err := setHealthy(healthy); err != nil {
		s.log.Error(err, "failed to update healthcheck file", "healthy", healthy)
	}
}
