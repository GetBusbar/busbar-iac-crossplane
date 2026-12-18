package config

// Values the configuration tests share, defined once.
const (
	testScopeCluster    = "cluster"
	testScopeNamespaced = "namespaced"
	testClusterGroup    = "busbar.busbar.crossplane.io"
	testNamespacedGroup = "busbar.busbar.m.crossplane.io"
	testConfig          = "config"
	testFieldName       = "name"
	testFieldSpec       = "spec"
	testHook            = "hook"
	testVirtualKeys     = "virtualkeys"
	testRedactor        = "redactor"
	testIssueSigV4      = "sigv4"
	testIssueOther      = "other"
	testForProvider     = "forProvider"
	testInitProvider    = "initProvider"
)
