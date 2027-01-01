package phone

// modelHook, when not nil, is called at the named points where two paths
// of a call can interleave, so that the model test (model_core_test.go)
// can choose their order. It is nil outside tests.
var modelHook func(point string)
