package search

import "math"

const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

func idf(docCount, docFreq int) float64 {
	n := float64(docFreq)
	return math.Log(1 + (float64(docCount)-n+0.5)/(n+0.5))
}

func bm25(idf, tf, lengthRatio float64) float64 {
	return idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*lengthRatio))
}
