// Package groupinfo resolves selected outbound tags and redacts helper identifiers in telemetry.
package groupinfo

import (
	"errors"

	A "github.com/sagernet/sing-box/adapter"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/getlantern/lantern-box/adapter"
)

// TracerName preserves the instrumentation scope across group implementations.
const TracerName = "github.com/getlantern/lantern-box/protocol/group"

// RealTag returns the current selection for a group and the outbound tag otherwise.
func RealTag(outbound A.Outbound) string {
	if group, isGroup := outbound.(A.OutboundGroup); isGroup {
		return group.Now()
	}
	return outbound.Tag()
}

// TagAttr redacts helper identifiers in outbound tag attributes.
func TagAttr(key, tag string) attribute.KeyValue {
	return attribute.String(key, adapter.RedactHelperTags(tag))
}

// RecordError removes helper identifiers from errors before recording them on span.
func RecordError(span trace.Span, err error) {
	if err == nil {
		return
	}
	if msg := err.Error(); adapter.RedactHelperTags(msg) != msg {
		err = errors.New(adapter.RedactHelperTags(msg))
	}
	span.RecordError(err)
}
