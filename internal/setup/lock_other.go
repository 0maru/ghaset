//go:build !linux && !darwin

package setup

import "errors"

func lockPool(string) (func(), error) {
	return nil, errors.New("runner setup requires Linux or macOS")
}
