package intake

import (
	"slices"
	"testing"
)

func TestExtractIncidentSignatureAndConflictVeto(t *testing.T) {
	sig1 := ExtractIncidentSignature(
		"order-api HTTP 502 gateway timeout trace_id=abc123 req_id=req-01",
		nil,
	)
	if !sig1.HasErrorSignal {
		t.Fatalf("expected HasErrorSignal=true for 502 timeout, got %+v", sig1)
	}
	if sig1.InstanceIDs["trace_id"] != "abc123" || sig1.InstanceIDs["request_id"] != "req-01" {
		t.Fatalf("unexpected extracted instance IDs: %+v", sig1.InstanceIDs)
	}

	// Same symptoms + same trace_id -> zero conflict, strong overlap -> coalesce!
	sigSame := ExtractIncidentSignature(
		"order-api 502 timeout error trace_id=abc123",
		nil,
	)
	if HasInstanceConflict(sig1.InstanceIDs, sigSame.InstanceIDs) {
		t.Fatalf("expected zero conflict for matching trace_id: %+v vs %+v", sig1.InstanceIDs, sigSame.InstanceIDs)
	}
	if !ShouldCoalesceSignatures(sig1, sigSame) {
		t.Fatalf("expected ShouldCoalesceSignatures=true for identical 502 order-api symptoms: %+v vs %+v", sig1, sigSame)
	}

	// Instance-ID Conflict Veto: trace_id=abc123 vs trace_id=def456 MUST NOT coalesce!
	sigConflictTrace := ExtractIncidentSignature(
		"order-api HTTP 502 gateway timeout trace_id=def456",
		nil,
	)
	if !HasInstanceConflict(sig1.InstanceIDs, sigConflictTrace.InstanceIDs) {
		t.Fatalf("expected instance conflict veto on trace_id abc123 vs def456")
	}
	if ShouldCoalesceSignatures(sig1, sigConflictTrace) {
		t.Fatalf("expected ShouldCoalesceSignatures=false when trace_id conflicts")
	}

	// Instance-ID Conflict Veto across req_id vs request_id aliases, plus job_id/task_id/order_id families.
	sigReqConflict := ExtractIncidentSignature(
		"order-api HTTP 502 gateway timeout request_id: req-99",
		nil,
	)
	if !HasInstanceConflict(sig1.InstanceIDs, sigReqConflict.InstanceIDs) {
		t.Fatalf("expected request_id/req_id family conflict veto")
	}
	sigOrderA := ExtractIncidentSignature("payment-worker 报错 网关超时 order_id=ord_100 job_id=job_1 task_id=T-010", nil)
	sigOrderB := ExtractIncidentSignature("payment-worker 报错 网关超时 order_id=ord_200", nil)
	if !HasInstanceConflict(sigOrderA.InstanceIDs, sigOrderB.InstanceIDs) || ShouldCoalesceSignatures(sigOrderA, sigOrderB) {
		t.Fatalf("expected order_id conflict veto: %+v vs %+v", sigOrderA.InstanceIDs, sigOrderB.InstanceIDs)
	}
	sigOrderNoID := ExtractIncidentSignature("payment-worker 报错 网关超时", nil)
	if !ShouldCoalesceSignatures(sigOrderA, sigOrderNoID) {
		t.Fatalf("expected CJK error phrase + service overlap without conflicting instance ID to coalesce: %+v vs %+v", sigOrderA, sigOrderNoID)
	}

	// Casual non-error discussion sharing service names MUST NOT coalesce.
	casualA := ExtractIncidentSignature("please review order-api and payment-worker architecture doc", nil)
	casualB := ExtractIncidentSignature("order-api and payment-worker architecture doc looks good", nil)
	if casualA.HasErrorSignal || ShouldCoalesceSignatures(casualA, casualB) {
		t.Fatalf("expected casual discussion without error signal NOT to coalesce: %+v", casualA)
	}

	// Distinct non-hyphenated services (`mysql` vs `redis`) or distinct CJK subsystems (`用户登录` vs `报表导出`) MUST NOT coalesce!
	sigMySQL := ExtractIncidentSignature("mysql 连接失败", nil)
	sigRedis := ExtractIncidentSignature("redis 连接失败", nil)
	if ShouldCoalesceSignatures(sigMySQL, sigRedis) {
		t.Fatalf("unrelated mysql vs redis failures MUST NOT coalesce: %+v vs %+v", sigMySQL, sigRedis)
	}
	sigLogin := ExtractIncidentSignature("用户登录报错失败", nil)
	sigExport := ExtractIncidentSignature("报表导出报错失败", nil)
	if ShouldCoalesceSignatures(sigLogin, sigExport) {
		t.Fatalf("unrelated CJK subsystem bugs MUST NOT coalesce: %+v vs %+v", sigLogin, sigExport)
	}
	sigLoginTimeout1 := ExtractIncidentSignature("用户登录连接超时", nil)
	sigLoginTimeout2 := ExtractIncidentSignature("用户登录请求超时", nil)
	if !ShouldCoalesceSignatures(sigLoginTimeout1, sigLoginTimeout2) {
		t.Fatalf("expected identical CJK subsystem timeouts to coalesce: %+v vs %+v", sigLoginTimeout1, sigLoginTimeout2)
	}
}

func TestStormKeywordsHintCoalescing(t *testing.T) {
	hints := []string{"workerPool", "scheduler"}
	sigA := ExtractIncidentSignatureWithHints("workerPool 报错 502", nil, hints)
	sigB := ExtractIncidentSignatureWithHints("workerPool 超时 502", nil, hints)
	if !ShouldCoalesceSignatures(sigA, sigB) {
		t.Fatalf("expected shared hint token + err:502 to coalesce, sigA=%+v sigB=%+v", sigA, sigB)
	}
	if !slices.Contains(sigA.Tokens, "hint:workerpool") {
		t.Fatalf("expected normalized hint token 'hint:workerpool', got %+v", sigA.Tokens)
	}
}
