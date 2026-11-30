//go:build !race

package service

// raceSlowdown scales timing bounds in tests; see race_on_test.go.
const raceSlowdown = 1
