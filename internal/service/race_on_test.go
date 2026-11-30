//go:build race

package service

// raceSlowdown scales timing bounds in tests: the race detector makes every
// request several times slower.
const raceSlowdown = 3
