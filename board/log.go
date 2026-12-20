//go:build tamago && !ramlog

package board

const ramEnd = dmaStart

func initLog()     {}
func logByte(byte) {}
func exit()        { PowerOff() }
