package observerimpl

import (
	"testing"
)

func BenchmarkLogErrorExtractorProcessLog_Baseline(b *testing.B) {
	obs := &logObs{
		content: "level=error Something bad happened here",
	}

	extractor := &LogErrorCountExtractor{}
	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		_ = extractor.ProcessLog(obs)
	}
}

func BenchmarkLogErrorExtractorProcessLog_Optimized(b *testing.B) {
	obs := &logObs{
		content: "level=error Something bad happened here",
		appSeverity: "error",
		appSeverityKnown: true,
		appSeverityComputed: true,
	}

	extractor := &LogErrorCountExtractor{}
	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		_ = extractor.ProcessLog(obs)
	}
}
