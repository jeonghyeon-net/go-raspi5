//go:build tamago && !ramlog

package board

const reserved = gib // nothing

func initLog()     {}
func logByte(byte) {}
func exit()        { PowerOff() }
