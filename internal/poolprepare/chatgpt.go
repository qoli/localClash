package poolprepare

import (
	"context"
	"path/filepath"

	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
)

type chatGPTPrefilter struct{}

func (chatGPTPrefilter) Probe(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
	opts := request.Options
	prober, err := chatgptavailable.NewMihomoProber(chatgptavailable.MihomoOptions{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir,
		GeoIPPath:   filepath.Join(opts.RuntimeDir, "geoip.dat"),
		Definitions: request.Input.Proxies, Concurrency: opts.Concurrency, EnhancedFilter: opts.EnhancedFilter,
	})
	if err != nil {
		return ProbeReport{}, err
	}
	pool, _ := poolcontract.Lookup(poolcontract.ChatGPTCapability)
	result, err := chatgptavailable.RebuildSelected(ctx, request.Input.Proxies, request.Names, prober, chatgptavailable.Options{
		SnapshotPath: filepath.Join(opts.ProbeDir, pool.Provider+".json"), VerifyStreaming: opts.EnhancedFilter,
		QualifiedLimit: request.Policy.QualifiedLimit,
	})
	if err != nil {
		return ProbeReport{}, err
	}
	qualified := result.Qualified
	result.Qualified, result.QualifiedCount = nil, 0
	return ProbeReport{Stages: []ProbeStage{{ID: StageChatGPT, Qualified: qualified, Measurements: result}}}, nil
}
