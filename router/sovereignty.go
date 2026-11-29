package router

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// DataPolicy controls where a key's data may go.
type DataPolicy string

const (
	PolicyLocalOnly DataPolicy = "local_only"
	PolicyCloudOK   DataPolicy = "cloud_ok"
)

// PIIDetector scans text for PII patterns.
type PIIDetector struct {
	patterns map[string]*regexp.Regexp
}

// NewPIIDetector creates a detector with built-in patterns.
func NewPIIDetector() *PIIDetector {
	return &PIIDetector{
		patterns: map[string]*regexp.Regexp{
			"iban":   regexp.MustCompile(`\b[A-Z]{2}\d{2}[A-Z0-9]{4}\d{7}([A-Z0-9]?){0,16}\b`),
			"email":  regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`),
			"phone":  regexp.MustCompile(`\b(\+?\d{1,3}[-.\s]?)?\(?\d{3}\)?[-.\s]?\d{3}[-.\s]?\d{4}\b`),
			"ssn":    regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`),
			"credit": regexp.MustCompile(`\b\d{4}[-\s]?\d{4}[-\s]?\d{4}[-\s]?\d{4}\b`),
			"cin":    regexp.MustCompile(`\b[A-Z]{1,2}\d{6,8}\b`),
			"ip":     regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`),
		},
	}
}

// Detect returns the list of PII types found in text.
func (d *PIIDetector) Detect(text string) []string {
	var found []string
	for name, re := range d.patterns {
		if re.MatchString(text) {
			found = append(found, name)
		}
	}
	lower := strings.ToLower(text)
	keywords := []string{
		"iban", "carte bancaire", "numero de securite sociale", "social security",
		"credit card", "password", "mot de passe", "confidential", "secret",
		"\u0631\u0642\u0645 \u0627\u0644\u062d\u0633\u0627\u0628", "\u0628\u0637\u0627\u0642\u0629 \u0627\u0626\u062a\u0645\u0627\u0646",
		"\u0643\u0644\u0645\u0629 \u0627\u0644\u0645\u0631\u0648\u0631", "\u0633\u0631\u064a", "confidentiel",
	}
	for _, kw := range keywords {
		if strings.Contains(lower, kw) {
			found = append(found, "keyword:"+kw)
		}
	}
	return found
}

// HasPII reports whether text contains any PII.
func (d *PIIDetector) HasPII(text string) bool {
	return len(d.Detect(text)) > 0
}

// SovereigntyPolicy checks if a request may use a cloud backend.
type SovereigntyPolicy struct {
	detector *PIIDetector
	auditLog []AuditEntry
	blocked  int64
}

// NewSovereigntyPolicy creates a policy with the given detector.
func NewSovereigntyPolicy() *SovereigntyPolicy {
	return &SovereigntyPolicy{detector: NewPIIDetector()}
}

// Check returns nil if the request may proceed to cloud, or an error if blocked.
func (p *SovereigntyPolicy) Check(text string, policy DataPolicy) error {
	if policy == PolicyLocalOnly {
		p.recordBlock(0, "local_only", nil)
		return fmt.Errorf("data_policy=local_only: cloud backend not allowed")
	}
	if pii := p.detector.Detect(text); len(pii) > 0 {
		p.recordBlock(0, "pii_detected", pii)
		return fmt.Errorf("PII detected: %v", pii)
	}
	return nil
}

// Package-level counter for router_sensitive_blocked_total.
var sovereigntyBlocked int64

// recordBlock logs a blocked request and increments the counter.
func (p *SovereigntyPolicy) recordBlock(keyID int, reason string, piiTypes []string) {
	p.blocked++
	sovereigntyBlocked++
	p.auditLog = append(p.auditLog, AuditEntry{
		KeyID:     keyID,
		Reason:    reason,
		PIITypes:  piiTypes,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
}

// BlockedCount returns the number of blocked requests for this policy instance.
func (p *SovereigntyPolicy) BlockedCount() int64 {
	return p.blocked
}

// AuditLog returns the blocked request audit trail.
func (p *SovereigntyPolicy) AuditLog() []AuditEntry {
	return p.auditLog
}

// BlockedCount returns the package-level counter.
func BlockedCount() int64 {
	return sovereigntyBlocked
}

// AuditEntry records a blocked request.
type AuditEntry struct {
	KeyID     int
	Reason    string
	PIITypes  []string
	Timestamp string
}
