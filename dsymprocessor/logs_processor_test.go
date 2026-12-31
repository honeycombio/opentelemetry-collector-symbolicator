package dsymprocessor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/honeycombio/opentelemetry-collector-symbolicator/dsymprocessor/internal/metadata"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/processor"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap/zaptest"
)

type symbolicatedLine struct {
	Line     int64
	Column   int64
	Function string
	URL      string
}

type testSymbolicator struct {
	SymbolicatedLines []symbolicatedLine
}

func (ts *testSymbolicator) clear() {
	ts.SymbolicatedLines = nil
}

func createTestTelemetry(t *testing.T) (*metadata.TelemetryBuilder, attribute.Set, func()) {
	testTel := componenttest.NewTelemetry()
	tb, err := metadata.NewTelemetryBuilder(testTel.NewTelemetrySettings())
	assert.NoError(t, err)

	attributes := attribute.NewSet(
		attribute.String("processor_type", "dsym_symbolicator"),
	)

	return tb, attributes, tb.Shutdown
}

func (ts *testSymbolicator) symbolicateFrame(ctx context.Context, debugId, binaryName string, addr uint64) ([]*mappedDSYMStackFrame, error) {
	if debugId != "6A8CB813-45F6-3652-AD33-778FD1EAB196" {
		return nil, errFailedToFindDSYM
	}
	frame := mappedDSYMStackFrame{
		path:      "MyFile.swift",
		instrAddr: 1,
		lang:      "swift",
		line:      1,
		symAddr:   1,
		symbol:    "main",
	}
	return []*mappedDSYMStackFrame{&frame}, nil
}

func TestProcessStackTrace(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	stacktrace := `0   CoreFoundation                      0x00000001835df228 7821F73C-378B-3A10-BE90-EF526B7DBA93 + 1155624
1   libobjc.A.dylib                     0x0000000180a79abc objc_exception_throw + 88
2   CoreFoundation                      0x00000001835e15fc 7821F73C-378B-3A10-BE90-EF526B7DBA93 + 1164796
3   Chateaux Bufeaux                    0x00000001025a0758 Chateaux Bufeaux + 231256
4   Chateaux Bufeaux                    0x00000001025a0834 Chateaux Bufeaux + 231476
5   Chateaux Bufeaux                    0x000000010259f2ac Chateaux Bufeaux + 225964
6   Chateaux Bufeaux                    0x0000000102577fd1 Chateaux Bufeaux + 65489
7   libswift_Concurrency.dylib          0x000000018f0a9241 DCB9E73A-92BA-3782-BC6D-3E1906622689 + 414273`

	s.clear()

	for _, preserveStack := range []bool{true, false} {
		t.Run(fmt.Sprintf("processAttributes with preserveStack = %s", strconv.FormatBool(preserveStack)), func(t *testing.T) {
			cfg.PreserveStackTrace = preserveStack

			logs := plog.NewLogs()
			resourceLog := logs.ResourceLogs().AppendEmpty()
			scopeLog := resourceLog.ScopeLogs().AppendEmpty()

			log := scopeLog.LogRecords().AppendEmpty()
			log.SetEventName("error")
			log.Attributes().PutEmpty(cfg.StackTraceAttributeKey).SetStr(stacktrace)
			log.Attributes().PutEmpty(cfg.BuildUUIDAttributeKey).SetStr("6A8CB813-45F6-3652-AD33-778FD1EAB196")
			log.Attributes().PutEmpty(cfg.AppExecutableAttributeKey).SetStr("Chateaux Bufeaux")

			processor.processStackTraceAttributes(ctx, log.Attributes(), log.Attributes())

			symbolicated, found := log.Attributes().Get(cfg.StackTraceAttributeKey)
			assert.True(t, found)

			expected := `0   CoreFoundation                      0x00000001835df228 7821F73C-378B-3A10-BE90-EF526B7DBA93 + 1155624
1   libobjc.A.dylib                     0x0000000180a79abc objc_exception_throw + 88
2   CoreFoundation                      0x00000001835e15fc 7821F73C-378B-3A10-BE90-EF526B7DBA93 + 1164796
3   Chateaux Bufeaux                    0x00000001025a0758 main (in Chateaux Bufeaux) (MyFile.swift:1) + 231256
4   Chateaux Bufeaux                    0x00000001025a0834 main (in Chateaux Bufeaux) (MyFile.swift:1) + 231476
5   Chateaux Bufeaux                    0x000000010259f2ac main (in Chateaux Bufeaux) (MyFile.swift:1) + 225964
6   Chateaux Bufeaux                    0x0000000102577fd1 main (in Chateaux Bufeaux) (MyFile.swift:1) + 65489
7   libswift_Concurrency.dylib          0x000000018f0a9241 DCB9E73A-92BA-3782-BC6D-3E1906622689 + 414273`

			assert.Equal(t, expected, symbolicated.Str())

			// Verify processor type and version attributes are included
			processorTypeAttr, ok := log.Attributes().Get("honeycomb.processor_type")
			assert.True(t, ok)
			assert.Equal(t, typeStr.String(), processorTypeAttr.Str())

			processorVersionAttr, ok := log.Attributes().Get("honeycomb.processor_version")
			assert.True(t, ok)
			assert.Equal(t, processorVersion, processorVersionAttr.Str())

			// no failures
			hasFailure, hasFailureAttr := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
			assert.True(t, hasFailureAttr)
			assert.False(t, hasFailure.Bool())
			_, hasFailureMessage := log.Attributes().Get(cfg.SymbolicatorErrorAttributeKey)
			assert.False(t, hasFailureMessage)

			// original json is preserved based on key
			originalStackTrace, found := log.Attributes().Get(cfg.OriginalStackTraceAttributeKey)
			if preserveStack {
				assert.True(t, found)
				assert.Equal(t, stacktrace, originalStackTrace.Str())
			} else {
				assert.False(t, found)
			}
		})
	}
}

func TestProcessMetricKit(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	jsonstr := `{
		"callStacks": [
			{
				"threadAttributed": true,
				"callStackRootFrames": [
					{
						"binaryUUID": "6527276E-A3D1-30FB-BA68-ACA33324D618",
						"offsetIntoBinaryTextSegment": 933484,
						"sampleCount": 1,
						"subFrames": [
							{
								"binaryUUID": "6527276E-A3D1-30FB-BA68-ACA33324D618",
								"offsetIntoBinaryTextSegment": 933200,
								"sampleCount": 1,
								"subFrames": [
									{
										"binaryUUID": "6A8CB813-45F6-3652-AD33-778FD1EAB196",
										"offsetIntoBinaryTextSegment": 100436,
										"sampleCount": 1,
										"subFrames": [
											{
												"binaryUUID": "189FE480-5D5B-3B89-9289-58BC88624420",
												"offsetIntoBinaryTextSegment": 68312,
												"sampleCount": 1,
												"binaryName": "dyld",
												"address": 7540112088
											}
										],
										"binaryName": "Chateaux Bufeaux",
										"address": 4365699156
									}
								],
								"binaryName": "SwiftUI",
								"address": 6968069456
							}
						],
						"binaryName": "SwiftUI",
						"address": 6968069740
					}
				]
			}
		]
	}`

	s.clear()

	for _, preserveStack := range []bool{true, false} {
		t.Run(fmt.Sprintf("processAttributes with preserveStack = %s", strconv.FormatBool(preserveStack)), func(t *testing.T) {
			cfg.PreserveStackTrace = preserveStack

			logs := plog.NewLogs()
			resourceLog := logs.ResourceLogs().AppendEmpty()
			scopeLog := resourceLog.ScopeLogs().AppendEmpty()

			log := scopeLog.LogRecords().AppendEmpty()
			log.SetEventName("metrickit.diagnostic.crash")
			log.Attributes().PutEmpty(cfg.MetricKitStackTraceAttributeKey).SetStr(jsonstr)

			processor.processMetricKitAttributes(ctx, log.Attributes())

			symbolicated, found := log.Attributes().Get(cfg.OutputMetricKitStackTraceAttributeKey)
			assert.True(t, found)

			expected := `SwiftUI(6527276E-A3D1-30FB-BA68-ACA33324D618) +933484
    SwiftUI(6527276E-A3D1-30FB-BA68-ACA33324D618) +933200
    Chateaux Bufeaux			0x18854 main (MyFile.swift:1) + 1
    dyld(189FE480-5D5B-3B89-9289-58BC88624420) +68312`

			assert.Equal(t, expected, symbolicated.Str())

			// Verify processor type and version attributes are included
			processorTypeAttr, ok := log.Attributes().Get("honeycomb.processor_type")
			assert.True(t, ok)
			assert.Equal(t, typeStr.String(), processorTypeAttr.Str())

			processorVersionAttr, ok := log.Attributes().Get("honeycomb.processor_version")
			assert.True(t, ok)
			assert.Equal(t, processorVersion, processorVersionAttr.Str())

			// no failures
			hasFailure, hasFailureAttr := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
			assert.True(t, hasFailureAttr)
			assert.False(t, hasFailure.Bool())
			_, hasFailureMessage := log.Attributes().Get(cfg.SymbolicatorErrorAttributeKey)
			assert.False(t, hasFailureMessage)

			// original json is preserved based on key
			metrickitJson, found := log.Attributes().Get(cfg.MetricKitStackTraceAttributeKey)
			if preserveStack {
				assert.True(t, found)
				assert.Equal(t, jsonstr, metrickitJson.Str())
			} else {
				assert.False(t, found)
			}

			exceptionType, found := log.Attributes().Get(cfg.OutputMetricKitExceptionTypeAttributeKey)
			assert.True(t, found)
			assert.Equal(t, "Unknown Error", exceptionType.Str())

			exceptionMessage, found := log.Attributes().Get(cfg.OutputMetricKitExceptionMessageAttributeKey)
			assert.True(t, found)
			assert.Equal(t, "Unknown Error", exceptionMessage.Str())
		})
	}
}

func TestProcessOTelMetricKit(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	jsonstr := `{
		"callStacks": [
			{
				"threadAttributed": true,
				"callStackFrames": [
					{
						"binaryUUID": "6527276E-A3D1-30FB-BA68-ACA33324D618",
						"offsetAddress": 933484,
						"sampleCount": 1,
						"binaryName": "SwiftUI",
						"address": 6968069740
					},
					{
						"binaryUUID": "6527276E-A3D1-30FB-BA68-ACA33324D618",
						"offsetAddress": 933200,
						"sampleCount": 1,
						"binaryName": "SwiftUI",
						"address": 6968069456
					},
					{
						"binaryUUID": "6A8CB813-45F6-3652-AD33-778FD1EAB196",
						"offsetAddress": 100436,
						"sampleCount": 1,
						"binaryName": "Chateaux Bufeaux",
						"address": 4365699156
					},
					{
						"binaryUUID": "189FE480-5D5B-3B89-9289-58BC88624420",
						"offsetAddress": 68312,
						"sampleCount": 1,
						"binaryName": "dyld",
						"address": 7540112088
					}
				]
			}
		]
	}`

	s.clear()

	for _, preserveStack := range []bool{true, false} {
		t.Run(fmt.Sprintf("processAttributes with preserveStack = %s", strconv.FormatBool(preserveStack)), func(t *testing.T) {
			cfg.PreserveStackTrace = preserveStack

			logs := plog.NewLogs()
			resourceLog := logs.ResourceLogs().AppendEmpty()
			scopeLog := resourceLog.ScopeLogs().AppendEmpty()

			log := scopeLog.LogRecords().AppendEmpty()
			log.SetEventName("metrickit.diagnostic.crash")
			log.Attributes().PutEmpty(cfg.MetricKitStackTraceAttributeKey).SetStr(jsonstr)

			processor.processMetricKitAttributes(ctx, log.Attributes())

			symbolicated, found := log.Attributes().Get(cfg.OutputMetricKitStackTraceAttributeKey)
			assert.True(t, found)

			expected := `SwiftUI(6527276E-A3D1-30FB-BA68-ACA33324D618) +933484
    SwiftUI(6527276E-A3D1-30FB-BA68-ACA33324D618) +933200
    Chateaux Bufeaux			0x18854 main (MyFile.swift:1) + 1
    dyld(189FE480-5D5B-3B89-9289-58BC88624420) +68312`

			assert.Equal(t, expected, symbolicated.Str())

			// Verify processor type and version attributes are included
			processorTypeAttr, ok := log.Attributes().Get("honeycomb.processor_type")
			assert.True(t, ok)
			assert.Equal(t, typeStr.String(), processorTypeAttr.Str())

			processorVersionAttr, ok := log.Attributes().Get("honeycomb.processor_version")
			assert.True(t, ok)
			assert.Equal(t, processorVersion, processorVersionAttr.Str())

			// no failures
			hasFailure, hasFailureAttr := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
			assert.True(t, hasFailureAttr)
			assert.False(t, hasFailure.Bool())
			_, hasFailureMessage := log.Attributes().Get(cfg.SymbolicatorErrorAttributeKey)
			assert.False(t, hasFailureMessage)

			// original json is preserved based on key
			metrickitJson, found := log.Attributes().Get(cfg.MetricKitStackTraceAttributeKey)
			if preserveStack {
				assert.True(t, found)
				assert.Equal(t, jsonstr, metrickitJson.Str())
			} else {
				assert.False(t, found)
			}

			exceptionType, found := log.Attributes().Get(cfg.OutputMetricKitExceptionTypeAttributeKey)
			assert.True(t, found)
			assert.Equal(t, "Unknown Error", exceptionType.Str())

			exceptionMessage, found := log.Attributes().Get(cfg.OutputMetricKitExceptionMessageAttributeKey)
			assert.True(t, found)
			assert.Equal(t, "Unknown Error", exceptionMessage.Str())
		})
	}
}

func TestMetricKitExceptionAttrs(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	jsonstr := `{ "callStacks": [] }`

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()

	log := scopeLog.LogRecords().AppendEmpty()
	log.SetEventName("metrickit.diagnostic.crash")
	log.Attributes().PutEmpty(cfg.MetricKitStackTraceAttributeKey).SetStr(jsonstr)
	log.Attributes().PutEmpty("metrickit.diagnostic.crash.exception.mach_exception.name").SetStr("exception type")
	log.Attributes().PutEmpty("metrickit.diagnostic.crash.exception.mach_exception.description").SetStr("message")

	processor.processMetricKitAttributes(ctx, log.Attributes())

	exceptionType, found := log.Attributes().Get(cfg.OutputMetricKitExceptionTypeAttributeKey)
	assert.True(t, found)
	assert.Equal(t, "exception type", exceptionType.Str())

	exceptionMessage, found := log.Attributes().Get(cfg.OutputMetricKitExceptionMessageAttributeKey)
	assert.True(t, found)
	assert.Equal(t, "message", exceptionMessage.Str())

	// add the objc ones, they should take precedence
	log.Attributes().PutEmpty("metrickit.diagnostic.crash.exception.objc.type").SetStr("objc exception type")
	log.Attributes().PutEmpty("metrickit.diagnostic.crash.exception.objc.message").SetStr("objc message")

	processor.processMetricKitAttributes(ctx, log.Attributes())

	exceptionType, found = log.Attributes().Get(cfg.OutputMetricKitExceptionTypeAttributeKey)
	assert.True(t, found)
	assert.Equal(t, "objc exception type", exceptionType.Str())

	exceptionMessage, found = log.Attributes().Get(cfg.OutputMetricKitExceptionMessageAttributeKey)
	assert.True(t, found)
	assert.Equal(t, "objc message", exceptionMessage.Str())
}

func TestProcessFailure_WrongKey(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	jsonstr := `{
		"callStacks": [
			{
				"threadAttributed": true,
				"callStackRootFrames": [
					{
						"binaryUUID": "6527276E",
						"offsetIntoBinaryTextSegment": 933484,
						"sampleCount": 1,
						"subFrames": [
							{
								"binaryUUID": "6527276E",
								"offsetIntoBinaryTextSegment": 933200,
								"sampleCount": 1,
								"subFrames": [
									{
										"binaryUUID": "6A8CB813",
										"offsetIntoBinaryTextSegment": 100436,
										"sampleCount": 1,
										"subFrames": [
											{
												"binaryUUID": "189FE480",
												"offsetIntoBinaryTextSegment": 68312,
												"sampleCount": 1,
												"binaryName": "dyld",
												"address": 7540112088
											}
										],
										"binaryName": "Chateaux Bufeaux",
										"address": 4365699156
									}
								],
								"binaryName": "SwiftUI",
								"address": 6968069456
							}
						],
						"binaryName": "SwiftUI",
						"address": 6968069740
					}
				]
			}
		]
	}`

	s.clear()

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()

	log := scopeLog.LogRecords().AppendEmpty()
	log.SetEventName("metrickit.diagnostic.crash")
	log.Attributes().PutEmpty("incorrect.attribute.key").SetStr(jsonstr)

	processor.processMetricKitAttributes(ctx, log.Attributes())

	_, found := log.Attributes().Get(cfg.OutputMetricKitStackTraceAttributeKey)
	assert.False(t, found)

	// has error
	hasFailure, hasFailureAttr := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.True(t, hasFailureAttr)
	assert.True(t, hasFailure.Bool())
	errorMessage, hasErrorMessage := log.Attributes().Get(cfg.SymbolicatorErrorAttributeKey)
	assert.True(t, hasErrorMessage)
	assert.Equal(t, "Invalid state! Called processMetricKitAttributes while missing metrickit.diagnostic.crash.exception.stacktrace_json attribute", errorMessage.Str())
}

func TestProcessFailure_InvalidJson(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)
	s := &testSymbolicator{}

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, s, tb, attributes)

	jsonstr := `not a json stacktrace`

	s.clear()

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()

	log := scopeLog.LogRecords().AppendEmpty()
	log.SetEventName("metrickit.diagnostic.crash")
	log.Attributes().PutEmpty("incorrect.attribute.key").SetStr(jsonstr)

	processor.processMetricKitAttributes(ctx, log.Attributes())

	_, found := log.Attributes().Get(cfg.OutputMetricKitStackTraceAttributeKey)
	assert.False(t, found)

	// has error
	hasFailure, hasFailureAttr := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.True(t, hasFailureAttr)
	assert.True(t, hasFailure.Bool())
	errorMessage, hasErrorMessage := log.Attributes().Get(cfg.SymbolicatorErrorAttributeKey)
	assert.True(t, hasErrorMessage)
	assert.Equal(t, "Invalid state! Called processMetricKitAttributes while missing metrickit.diagnostic.crash.exception.stacktrace_json attribute", errorMessage.Str())
}

// testSymbolicatorWithErrors simulates a symbolicator that can return FetchErrors or other errors
type testSymbolicatorWithErrors struct {
	returnFetchError bool
	callCount        int
	err              error
}

func (m *testSymbolicatorWithErrors) symbolicateFrame(ctx context.Context, debugId, binaryName string, addr uint64) ([]*mappedDSYMStackFrame, error) {
	m.callCount++
	if m.err != nil {
		if m.returnFetchError {
			return nil, &FetchError{DebugID: debugId, Err: m.err}
		}
		return nil, m.err
	}
	return []*mappedDSYMStackFrame{
		{path: "Source.swift", line: 42, symbol: "function"},
	}, nil
}

func TestErrorCaching_GenericStackTrace(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	// Create a symbolicator that returns FetchError (simulating missing dSYM)
	symbolicator := &testSymbolicatorWithErrors{
		returnFetchError: true,
		err:              errors.New("404 not found"),
	}

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, symbolicator, tb, attributes)

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	resourceLog.Resource().Attributes().PutStr(cfg.BuildUUIDAttributeKey, "6A8CB813-45F6-3652-AD33-778FD1EAB196")
	resourceLog.Resource().Attributes().PutStr(cfg.AppExecutableAttributeKey, "MyApp")
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()
	log := scopeLog.LogRecords().AppendEmpty()

	// Create a stacktrace with 10 lines all referencing the same binary/UUID
	stackLines := []string{}
	for i := 0; i < 10; i++ {
		stackLines = append(stackLines, fmt.Sprintf("%d MyApp 0x100%06x MyApp + %d", i, 1000+i*100, 1000+i*100))
	}
	log.Attributes().PutStr(cfg.StackTraceAttributeKey, strings.Join(stackLines, "\n"))

	processor.processStackTraceAttributes(ctx, log.Attributes(), resourceLog.Resource().Attributes())

	// Should only call symbolicate ONCE for the first line, then reuse cached error
	// This validates the 90% reduction in failed fetches claim (1 call instead of 10)
	assert.Equal(t, 1, symbolicator.callCount,
		"Expected only 1 symbolication call for 10 lines with same missing UUID (90%% reduction)")

	// Verify symbolication_failed attribute is set
	failed, ok := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.True(t, ok)
	assert.True(t, failed.Bool())
}

func TestErrorCaching_MissingDSYMFallback_GenericStackTrace(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	// Simulate a missing dSYM (e.g. a system framework never uploaded to S3).
	// The underlying store error wraps errFailedToFindDSYM, just like the real
	// dsymStore does, and it's surfaced through a FetchError so it gets cached.
	symbolicator := &testSymbolicatorWithErrors{
		returnFetchError: true,
		err:              fmt.Errorf("%w: some/path", errFailedToFindDSYM),
	}

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, symbolicator, tb, attributes)

	uuid := "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"
	line0 := fmt.Sprintf("0 UIKitCore 0x0000000180001000 %s + 1000", uuid)
	line1 := fmt.Sprintf("1 UIKitCore 0x0000000180002000 %s + 2000", uuid)

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	resourceLog.Resource().Attributes().PutStr(cfg.BuildUUIDAttributeKey, "6A8CB813-45F6-3652-AD33-778FD1EAB196")
	resourceLog.Resource().Attributes().PutStr(cfg.AppExecutableAttributeKey, "MyApp")
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()
	log := scopeLog.LogRecords().AppendEmpty()
	log.Attributes().PutStr(cfg.StackTraceAttributeKey, line0+"\n"+line1)

	processor.processStackTraceAttributes(ctx, log.Attributes(), resourceLog.Resource().Attributes())

	// Only the first occurrence should hit the symbolicator; the second reuses the cache.
	assert.Equal(t, 1, symbolicator.callCount)

	// Both lines should fall back gracefully to the original line instead of failing the record.
	stackTrace, ok := log.Attributes().Get(cfg.StackTraceAttributeKey)
	assert.True(t, ok)
	assert.Equal(t, line0+"\n"+line1, stackTrace.Str())

	// The record should NOT be marked as a symbolication failure.
	failed, hasFailure := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.False(t, hasFailure && failed.Bool())
}

func TestErrorCaching_MetricKit(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	// Create a symbolicator that returns FetchError (simulating missing dSYM)
	symbolicator := &testSymbolicatorWithErrors{
		returnFetchError: true,
		err:              errors.New("404 not found"),
	}

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, symbolicator, tb, attributes)

	// Create a MetricKit JSON with nested frames (all with same UUID)
	uuid := "6A8CB813-45F6-3652-AD33-778FD1EAB196"
	metrickitJSON := fmt.Sprintf(`{
		"callStacks": [
			{
				"callStackRootFrames": [
					{
						"binaryUUID": "%s",
						"binaryName": "MyApp",
						"offsetIntoBinaryTextSegment": 1000,
						"subFrames": [
							{
								"binaryUUID": "%s",
								"binaryName": "MyApp",
								"offsetIntoBinaryTextSegment": 2000,
								"subFrames": [
									{
										"binaryUUID": "%s",
										"binaryName": "MyApp",
										"offsetIntoBinaryTextSegment": 3000,
										"subFrames": [
											{
												"binaryUUID": "%s",
												"binaryName": "MyApp",
												"offsetIntoBinaryTextSegment": 4000
											}
										]
									}
								]
							}
						]
					}
				]
			}
		]
	}`, uuid, uuid, uuid, uuid)

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()
	log := scopeLog.LogRecords().AppendEmpty()
	log.Attributes().PutStr(cfg.MetricKitStackTraceAttributeKey, metrickitJSON)

	processor.processMetricKitAttributes(ctx, log.Attributes())

	// Should only call symbolicate ONCE for the first frame, then reuse cached error
	// for the remaining 3 frames (75% reduction: 1 call instead of 4)
	assert.Equal(t, 1, symbolicator.callCount,
		"Expected only 1 symbolication call for 4 frames with same missing UUID (75%% reduction)")

	// Verify symbolication_failed attribute is set
	failed, ok := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.True(t, ok)
	assert.True(t, failed.Bool())
}

func TestErrorCaching_MissingDSYMFallback_MetricKit(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	// Simulate a missing dSYM (e.g. a system framework never uploaded to S3).
	// The underlying store error wraps errFailedToFindDSYM, just like the real
	// dsymStore does, and it's surfaced through a FetchError so it gets cached.
	symbolicator := &testSymbolicatorWithErrors{
		returnFetchError: true,
		err:              fmt.Errorf("%w: some/path", errFailedToFindDSYM),
	}

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, symbolicator, tb, attributes)

	// Same UUID appears in multiple frames, like a system framework (e.g.
	// UIKitCore) that shows up repeatedly in a MetricKit crash stack.
	uuid := "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"
	metrickitJSON := fmt.Sprintf(`{
		"callStacks": [
			{
				"callStackRootFrames": [
					{
						"binaryUUID": "%s",
						"binaryName": "UIKitCore",
						"offsetIntoBinaryTextSegment": 1000,
						"subFrames": [
							{
								"binaryUUID": "%s",
								"binaryName": "UIKitCore",
								"offsetIntoBinaryTextSegment": 2000
							}
						]
					}
				]
			}
		]
	}`, uuid, uuid)

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()
	log := scopeLog.LogRecords().AppendEmpty()
	log.Attributes().PutStr(cfg.MetricKitStackTraceAttributeKey, metrickitJSON)

	processor.processMetricKitAttributes(ctx, log.Attributes())

	// Only the first occurrence should hit the symbolicator; the second reuses the cache.
	assert.Equal(t, 1, symbolicator.callCount)

	// Both frames should fall back gracefully instead of failing the whole record.
	stackTrace, ok := log.Attributes().Get(cfg.OutputMetricKitStackTraceAttributeKey)
	assert.True(t, ok)
	assert.Contains(t, stackTrace.Str(), fmt.Sprintf("UIKitCore(%s) +1000", uuid))
	assert.Contains(t, stackTrace.Str(), fmt.Sprintf("UIKitCore(%s) +2000", uuid))

	// The record should NOT be marked as a symbolication failure.
	failed, hasFailure := log.Attributes().Get(cfg.SymbolicatorFailureAttributeKey)
	assert.False(t, hasFailure && failed.Bool())
}

func TestDeduplication_GenericStackTrace(t *testing.T) {
	tests := []struct {
		name              string
		numLines          int
		returnFetchError  bool
		symbolicatorError error
		expectCallCount   int
		description       string
	}{
		{
			name:              "successful symbolication calls for each line",
			numLines:          10,
			returnFetchError:  false,
			symbolicatorError: nil,
			expectCallCount:   10,
			description:       "Each line should be symbolicated independently when successful",
		},
		{
			name:              "FetchError is cached and reused within stacktrace",
			numLines:          10,
			returnFetchError:  true,
			symbolicatorError: errors.New("404 not found"),
			expectCallCount:   1,
			description:       "FetchError should be cached after first line, 90% reduction in calls",
		},
		{
			name:              "non-FetchError is NOT cached",
			numLines:          5,
			returnFetchError:  false,
			symbolicatorError: errors.New("parse error"),
			expectCallCount:   5,
			description:       "Parse errors should not be cached, each line attempts symbolication",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := createDefaultConfig().(*Config)

			tb, attributes, cleanup := createTestTelemetry(t)
			defer cleanup()

			symbolicator := &testSymbolicatorWithErrors{
				returnFetchError: tt.returnFetchError,
				err:              tt.symbolicatorError,
			}

			processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
				TelemetrySettings: component.TelemetrySettings{
					Logger: zaptest.NewLogger(t),
				},
			}, symbolicator, tb, attributes)

			logs := plog.NewLogs()
			resourceLog := logs.ResourceLogs().AppendEmpty()
			resourceLog.Resource().Attributes().PutStr(cfg.BuildUUIDAttributeKey, "6A8CB813-45F6-3652-AD33-778FD1EAB196")
			resourceLog.Resource().Attributes().PutStr(cfg.AppExecutableAttributeKey, "MyApp")
			scopeLog := resourceLog.ScopeLogs().AppendEmpty()
			log := scopeLog.LogRecords().AppendEmpty()

			// Create stacktrace lines
			stackLines := []string{}
			for i := 0; i < tt.numLines; i++ {
				stackLines = append(stackLines, fmt.Sprintf("%d MyApp 0x100%06x MyApp + %d", i, 1000+i*100, 1000+i*100))
			}
			log.Attributes().PutStr(cfg.StackTraceAttributeKey, strings.Join(stackLines, "\n"))

			processor.processStackTraceAttributes(ctx, log.Attributes(), resourceLog.Resource().Attributes())

			assert.Equal(t, tt.expectCallCount, symbolicator.callCount, tt.description)
		})
	}
}

func TestDeduplication_MultipleUUIDs(t *testing.T) {
	ctx := context.Background()
	cfg := createDefaultConfig().(*Config)

	tb, attributes, cleanup := createTestTelemetry(t)
	defer cleanup()

	// Create a symbolicator that returns FetchError
	symbolicator := &testSymbolicatorWithErrors{
		returnFetchError: true,
		err:              errors.New("404 not found"),
	}

	processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
		TelemetrySettings: component.TelemetrySettings{
			Logger: zaptest.NewLogger(t),
		},
	}, symbolicator, tb, attributes)

	logs := plog.NewLogs()
	resourceLog := logs.ResourceLogs().AppendEmpty()
	resourceLog.Resource().Attributes().PutStr(cfg.BuildUUIDAttributeKey, "6A8CB813-45F6-3652-AD33-778FD1EAB196")
	resourceLog.Resource().Attributes().PutStr(cfg.AppExecutableAttributeKey, "MyApp")
	scopeLog := resourceLog.ScopeLogs().AppendEmpty()
	log := scopeLog.LogRecords().AppendEmpty()

	// Create stacktrace with 3 different library UUIDs (3 lines each = 9 total)
	stackLines := []string{
		// UUID1 (3 lines)
		"0 LibA 0x1001000 11111111-1111-1111-1111-111111111111 + 1000",
		"1 LibA 0x1002000 11111111-1111-1111-1111-111111111111 + 2000",
		"2 LibA 0x1003000 11111111-1111-1111-1111-111111111111 + 3000",
		// UUID2 (3 lines)
		"3 LibB 0x2001000 22222222-2222-2222-2222-222222222222 + 1000",
		"4 LibB 0x2002000 22222222-2222-2222-2222-222222222222 + 2000",
		"5 LibB 0x2003000 22222222-2222-2222-2222-222222222222 + 3000",
		// UUID3 (3 lines)
		"6 LibC 0x3001000 33333333-3333-3333-3333-333333333333 + 1000",
		"7 LibC 0x3002000 33333333-3333-3333-3333-333333333333 + 2000",
		"8 LibC 0x3003000 33333333-3333-3333-3333-333333333333 + 3000",
	}
	log.Attributes().PutStr(cfg.StackTraceAttributeKey, strings.Join(stackLines, "\n"))

	processor.processStackTraceAttributes(ctx, log.Attributes(), resourceLog.Resource().Attributes())

	// Should make 3 calls (one per unique UUID), not 9
	assert.Equal(t, 3, symbolicator.callCount,
		"Expected 3 symbolication calls for 3 different UUIDs (one per UUID, cached for remaining frames)")
}

func TestLanguageFiltering(t *testing.T) {
	tests := []struct {
		name             string
		allowedLanguages []string
		signalLanguage   string
		hasLanguageAttr  bool
		shouldProcess    bool
	}{
		{
			name:             "empty allowed languages processes all signals",
			allowedLanguages: []string{},
			signalLanguage:   "java",
			hasLanguageAttr:  true,
			shouldProcess:    true,
		},
		{
			name:             "matching language processes signal",
			allowedLanguages: []string{"swift"},
			signalLanguage:   "swift",
			hasLanguageAttr:  true,
			shouldProcess:    true,
		},
		{
			name:             "non-matching language skips signal",
			allowedLanguages: []string{"swift"},
			signalLanguage:   "java",
			hasLanguageAttr:  true,
			shouldProcess:    false,
		},
		{
			name:             "missing language attribute skips signal when filtering enabled",
			allowedLanguages: []string{"swift"},
			signalLanguage:   "",
			hasLanguageAttr:  false,
			shouldProcess:    false,
		},
		{
			name:             "case insensitive matching",
			allowedLanguages: []string{"Swift"},
			signalLanguage:   "SWIFT",
			hasLanguageAttr:  true,
			shouldProcess:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := &Config{
				StackTraceAttributeKey:          "exception.stacktrace",
				SymbolicatorFailureAttributeKey: "exception.symbolicator.failed",
				BuildUUIDAttributeKey:           "build_uuid",
				AppExecutableAttributeKey:       "app_executable",
				LanguageAttributeKey:            "telemetry.sdk.language",
				AllowedLanguages:                tt.allowedLanguages,
			}

			tb, attributes, cleanup := createTestTelemetry(t)
			defer cleanup()

			symbolicator := &testSymbolicatorWithErrors{
				returnFetchError: false,
				err:              nil,
			}

			processor := newSymbolicatorProcessor(ctx, cfg, processor.Settings{
				TelemetrySettings: component.TelemetrySettings{
					Logger: zaptest.NewLogger(t),
				},
			}, symbolicator, tb, attributes)

			logs := plog.NewLogs()
			rl := logs.ResourceLogs().AppendEmpty()
			rl.Resource().Attributes().PutStr("build_uuid", "test-uuid")
			rl.Resource().Attributes().PutStr("app_executable", "MyApp")

			sl := rl.ScopeLogs().AppendEmpty()
			lr := sl.LogRecords().AppendEmpty()

			attrs := lr.Attributes()
			attrs.PutStr("exception.stacktrace", "0 MyApp 0x100000 AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE + 1000")

			if tt.hasLanguageAttr {
				attrs.PutStr("telemetry.sdk.language", tt.signalLanguage)
			}

			result, err := processor.processLogs(ctx, logs)

			assert.NoError(t, err)
			assert.NotNil(t, result)

			processedAttrs := result.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).Attributes()

			_, hasProcessorType := processedAttrs.Get("honeycomb.processor_type")

			if tt.shouldProcess {
				assert.True(t, hasProcessorType)
			} else {
				assert.False(t, hasProcessorType)
				assert.Equal(t, 0, symbolicator.callCount)
			}
		})
	}
}
