package windows

import "testing"

type testAPMInjectInstallSuite struct {
	baseSuite
}

func TestAPMInjectInstalls(t *testing.T) {
	e2e.Run(t, &testAPMInjectInstallSuite{},
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()),
	)
}

func (s *testAPMInjectInstallSuite) TestExperiment() {
	s.Installer().Install()
}

func (s *testAPMInjectInstallSuite) TestStopExperiment() {
	s.Installer().Install()
}
