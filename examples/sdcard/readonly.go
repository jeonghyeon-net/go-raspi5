//go:build tamago && readonly

package main

import "github.com/jeonghyeon-net/go-raspi5/sd"

func open() (*sd.Card, error) { return sd.OpenReadOnly() }
