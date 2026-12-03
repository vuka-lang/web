//go:build !unix

package hostengine

func maxRSS() int64 { return 0 }
