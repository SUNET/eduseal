package helpers

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestInputError(t *testing.T) {
	t.Run("input errors are found, also when wrapped", func(t *testing.T) {
		for _, inputErr := range inputErrors {
			assert.Same(t, inputErr, InputError(inputErr), inputErr.Title)
			assert.Same(t, inputErr, InputError(fmt.Errorf("%w: %w", inputErr, errors.New("detail"))), inputErr.Title)
		}
	})

	t.Run("other errors are not input errors", func(t *testing.T) {
		assert.Nil(t, InputError(nil))
		assert.Nil(t, InputError(errors.New("hsm down")))
		assert.Nil(t, InputError(ErrSealFailed))
		assert.Nil(t, InputError(ErrPKCS11NotOpen))
	})
}
