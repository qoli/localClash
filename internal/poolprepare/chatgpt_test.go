package poolprepare

import (
	"localclash/internal/poolcontract"
	"os"
	"testing"
)

func TestOnlyCommunicationQualificationsAreRegistered(t *testing.T) {
	core, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, enhanced := range []bool{false, true} {
		for _, pool := range poolcontract.All() {
			test, err := definitionFor(pool.Capability, Options{CorePath: core, ProbeDir: t.TempDir(), EnhancedFilter: enhanced})
			if err != nil {
				t.Fatal(err)
			}
			d := test.Definition()
			if d.ID != pool.Capability || d.Budget.Mode != TimeBudget || d.Budget.Duration != DefaultTestDuration || d.Delivery.OnInsufficient != PublishCurrent || len(d.Steps) == 0 {
				t.Fatalf("definition %+v", d)
			}
			if !poolcontract.IsChatGPT(pool.Capability) && pool.Capability != poolcontract.SMTPCapability {
				t.Fatalf("generic optimization pool remains: %+v", pool)
			}
		}
	}
	if _, err := definitionFor(poolcontract.RetiredAutoCapability, Options{}); err == nil {
		t.Fatal("retired general pool still runs")
	}
}
