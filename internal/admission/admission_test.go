package admission

import "testing"

func TestNotificationBudget(t *testing.T) {
	for n := 1; n <= 100; n++ {
		for _, reads := range []int{1, 2, 10, 32, 100} {
			before, _ := PartitionNotifications(n, reads, 1)
			b, jobs := PartitionNotifications(n, reads, 2)
			if before.Create.Stats() != b.Create.Stats() || before.Action.Stats() != b.Action.Stats() || before.Worker.Stats() != b.Worker.Stats() {
				t.Fatalf("交易及回收预算变化 %d/%d", n, reads)
			}
			set := map[*Gate]bool{}
			total := 0
			for _, g := range []*Gate{b.Read, b.Create, b.Action, b.Worker, jobs} {
				if !set[g] {
					set[g] = true
					total += g.Stats().Limit
				}
				if g.Stats().Limit < 1 {
					t.Fatal("无可用额度")
				}
			}
			if total != n {
				t.Fatalf("预算 %d 实际 %d", n, total)
			}
		}
	}
}
