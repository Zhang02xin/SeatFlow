package repository

import "context"

type InventoryAudit struct {
	OrderCount, ItemCount, AllocationCount                                                     int
	DuplicateSeats, DuplicateKeys, WrongHolds, WrongItems, WrongTotal, InvalidOwner, WrongTime int
}

// AuditInventory 可与通知审计在同一只读快照执行。
func AuditInventory(ctx context.Context, db auditQuery) (InventoryAudit, error) {
	var a InventoryAudit
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*),
			COALESCE(SUM(o.created_at >= o.expires_at OR
				(o.status='PAID' AND (o.paid_at IS NULL OR o.paid_at < o.created_at OR o.paid_at >= o.expires_at)) OR
				(o.status='EXPIRED' AND (o.closed_at IS NULL OR o.closed_at < o.expires_at)) OR
				(o.status='CANCELLED' AND (o.closed_at IS NULL OR o.closed_at < o.created_at))),0),
			COALESCE(SUM(COALESCE(i.n,0) <> o.seat_count),0),
			COALESCE(SUM(COALESCE(i.total,0) <> o.total_minor),0),
			COALESCE(SUM(COALESCE(a.n,0) <> CASE
				WHEN o.status IN ('PENDING_PAYMENT','PAID') THEN o.seat_count ELSE 0 END),0)
		FROM orders o
		LEFT JOIN (SELECT order_id,COUNT(*) n,SUM(unit_price_minor) total FROM order_items GROUP BY order_id) i ON i.order_id=o.id
		LEFT JOIN (SELECT order_id,COUNT(*) n FROM seat_allocations GROUP BY order_id) a ON a.order_id=o.id`).
		Scan(&a.OrderCount, &a.WrongTime, &a.WrongItems, &a.WrongTotal, &a.WrongHolds)
	if err != nil {
		return a, err
	}
	err = db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM order_items),
		(SELECT COUNT(*) FROM seat_allocations),
		(SELECT COUNT(*) FROM (SELECT 1 FROM seat_allocations GROUP BY showtime_id,seat_id HAVING COUNT(*)>1) d),
		(SELECT COUNT(*) FROM (SELECT 1 FROM orders GROUP BY buyer_id,request_key HAVING COUNT(*)>1) d),
		(SELECT COUNT(*) FROM seat_allocations a LEFT JOIN order_items i
			ON i.order_id=a.order_id AND i.showtime_id=a.showtime_id AND i.seat_id=a.seat_id WHERE i.order_id IS NULL)`).
		Scan(&a.ItemCount, &a.AllocationCount, &a.DuplicateSeats, &a.DuplicateKeys, &a.InvalidOwner)
	if err != nil {
		return a, err
	}

	return a, nil
}
