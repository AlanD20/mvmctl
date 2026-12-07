package firewall

import (
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const (
	netlinkAttributeHeaderBytes     = 4
	kernelNetfilterMessageBytes     = netlinkHeaderBytes + netfilterHeaderBytes
	kernelObservationTableDumpCount = 4 // rules, sets, objects and flowtables
)

// validateKernelObservationCapacity proves the generated shape fits the collector and decoder budgets.
// For a set dump, assume the kernel may return each key in its own message. Packing can only reduce the
// total; admission does not depend on a kernel's skb allocation size or element traversal order.
func validateKernelObservationCapacity(target compiledGeneration) error {
	if target.empty {
		return nil
	}
	tables := [...]compiledTable{target.bridge, target.inet}
	if len(target.bridge.rules)+len(target.inet.rules) > maxKernelObservationRules {
		return invalidGeneration("exact kernel readback rule count exceeds limit")
	}
	chains := len(target.bridge.chains) + len(target.inet.chains)
	// Two generation brackets, one reply per table and chain, and NLMSG_DONE per table dump.
	fixedReplies := 2 + len(tables) + chains + kernelObservationTableDumpCount*len(tables)
	budget := kernelObservationReceiveBudget{
		messages: fixedReplies,
		bytes:    fixedReplies * maxKernelObservationMessageBytes,
	}
	expressions := 0
	for _, table := range tables {
		for _, compiled := range table.rules {
			rule := compiled.rule
			count := len(rule.Exprs)
			if count == 0 || count > maxKernelObservationExpressionsPerRule {
				return invalidGeneration("exact kernel readback expression count per rule exceeds limit")
			}
			expressions += count
			if expressions > maxKernelObservationExpressions {
				return invalidGeneration("exact kernel readback expression count exceeds limit")
			}
			if err := reserveKernelRuleReadback(&budget, compiled); err != nil {
				return err
			}
		}
		for _, set := range table.labelAddressSets {
			if err := reserveKernelSetReadback(&budget, table.table.Name, set.name, len(set.keys), 0); err != nil {
				return err
			}
		}
		if table.secondarySet != nil {
			timed := 0
			for _, ip := range target.floatingIPs {
				if ip.ownerVMID != "" && ip.lifetime == FloatingIPFinite {
					timed++
				}
			}
			err := reserveKernelSetReadback(
				&budget, table.table.Name, table.secondarySet.Name, len(table.secondaryOwners), timed,
			)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func reserveKernelRuleReadback(budget *kernelObservationReceiveBudget, compiled compiledRule) error {
	rule := compiled.rule
	// The binder uses the same fixed-size generation ID for every rule.
	userdata := len(ruleUserDataMagic) + 2 + 64 + len(compiled.identity)
	if userdata > maxKernelObservationUserdataBytes || userdata > unix.NFT_USERDATA_MAXLEN {
		return invalidGeneration("rule userdata exceeds kernel encoding or readback limit")
	}
	expressions := 0
	for _, expression := range rule.Exprs {
		expressions += kernelObservedExpressionBytes(expression)
	}
	size := kernelNetfilterMessageBytes +
		netlinkAttributeBytes(len(rule.Table.Name)+1) + netlinkAttributeBytes(len(rule.Chain.Name)+1) +
		2*netlinkAttributeBytes(8) + netlinkAttributeBytes(0) + // handle, predecessor, alignment pad
		netlinkAttributeBytes(userdata) + netlinkAttributeBytes(expressions)
	if size > maxKernelObservationMessageBytes {
		return invalidGeneration("exact kernel readback rule message exceeds size limit")
	}
	return reserveKernelReadback(budget, 1, size)
}

func reserveKernelSetReadback(budget *kernelObservationReceiveBudget, table, set string, keys, timed int) error {
	if keys > maxKernelObservationSetElements {
		return invalidGeneration("exact kernel readback set element count exceeds limit")
	}
	names := netlinkAttributeBytes(len(table)+1) + netlinkAttributeBytes(len(set)+1)
	elementEnvelope := kernelNetfilterMessageBytes + names + netlinkAttributeBytes(0)
	elementMessage := elementEnvelope + kernelSetKeyElementBytes
	// The timed kernel payload adds timeout and expiration, with possible alignment pads.
	timedBytes := 2 * (netlinkAttributeBytes(8) + netlinkAttributeBytes(0))
	// Set metadata allows a backend string, seven 32-bit fields, a timeout and handle, one pad,
	// six bytes of userdata, and the two-field concatenation descriptor with optional size.
	metadata := kernelNetfilterMessageBytes + names + netlinkAttributeBytes(maxKernelObservationStringBytes) +
		7*netlinkAttributeBytes(4) + 2*netlinkAttributeBytes(8) + netlinkAttributeBytes(0) +
		netlinkAttributeBytes(6) + netlinkAttributeBytes(netlinkAttributeBytes(4)+
		netlinkAttributeBytes(2*netlinkAttributeBytes(netlinkAttributeBytes(4))))
	done := netlinkHeaderBytes + netlinkAttributeHeaderBytes // NLMSG_DONE carries a 32-bit result
	// A final dump callback can emit an empty list in addition to the DONE message.
	return reserveKernelReadback(budget, 3+keys, metadata+done+elementEnvelope+keys*elementMessage+timed*timedBytes)
}

func reserveKernelReadback(budget *kernelObservationReceiveBudget, messages, size int) error {
	if messages > maxKernelObservationMessages-budget.messages {
		return invalidGeneration("exact kernel readback message count exceeds limit")
	}
	if size > maxKernelObservationBytes-budget.bytes {
		return invalidGeneration("exact kernel readback byte count exceeds limit")
	}
	budget.messages += messages
	budget.bytes += size
	return nil
}

func netlinkAttributeBytes(payload int) int {
	return (netlinkAttributeHeaderBytes + payload + 3) &^ 3
}

// Sizes follow the accepted readback attributes in decodeKernelExpression. All records have
// a list wrapper, the expression name, and a nested data attribute. The library remains the encoder.
func kernelObservedExpressionBytes(expression expr.Any) int {
	const u32 = 8 // aligned four-byte attribute header and four-byte value
	nestedValue := func(size int) int { return netlinkAttributeBytes(netlinkAttributeBytes(size)) }
	var name string
	var data int
	switch value := expression.(type) {
	case *expr.Meta:
		name, data = "meta", 2*u32
	case *expr.Masq:
		name = "masq"
	case *expr.Bitwise:
		name, data = "bitwise", 4*u32+nestedValue(len(value.Mask))+nestedValue(len(value.Xor))
	case *expr.Cmp:
		name, data = "cmp", 2*u32+nestedValue(len(value.Data))
	case *expr.Ct:
		name, data = "ct", 2*u32
		if value.Key == expr.CtKeyPROTODST {
			data += netlinkAttributeBytes(1)
		}
	case *expr.Payload:
		name, data = "payload", 4*u32
	case *expr.Range:
		name, data = "range", 2*u32+nestedValue(len(value.FromData))+nestedValue(len(value.ToData))
	case *expr.Verdict:
		name, data = "immediate", u32+netlinkAttributeBytes(netlinkAttributeBytes(u32))
	case *expr.Lookup:
		name, data = "lookup", 2*u32+netlinkAttributeBytes(len(value.SetName)+1)
	}
	return netlinkAttributeBytes(netlinkAttributeBytes(len(name)+1) + netlinkAttributeBytes(data))
}
