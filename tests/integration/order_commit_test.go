//go:build integration

package integration

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	mysqldriver "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func verifyOrderCommitAck(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	for _, committed := range []bool{true, false} {
		name, body := "committed", reservationOne
		if !committed {
			name, body = "rolled-back", `{"showtime_id":"101","seat_ids":["702"]}`
		}
		t.Run(name, func(t *testing.T) {
			raw := cfg.Clone()
			raw.ParseTime = true
			raw.Loc = time.UTC
			real, err := mysqldriver.NewConnector(raw)
			requireOK(t, err)
			connector := &lostAckConnector{Connector: real, committed: committed}
			pool := sql.OpenDB(connector)
			t.Cleanup(func() { requireOK(t, pool.Close()) })
			faultDB, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: pool}), &gorm.Config{})
			requireOK(t, err)
			base := reservationTestServer(t, faultDB)
			first := submitReservation(t.Context(), base, "501", name, body)
			retryStatus := 200
			if committed {
				expectReservation(t, first, 200, "")
			} else {
				expectReservation(t, first, 503, "ORDER_RESULT_UNKNOWN")
				retryStatus = 201
			}
			assertEqual(t, "提交未知时未在服务端重跑写事务", int32(1), connector.attempts.Load())
			if connector.connections.Load() < 2 {
				t.Fatal("回执丢失后应通过新的 MySQL 连接核对")
			}
			assertReservationTables(t, db, 1, 1, 1)
			retry := submitReservation(t.Context(), base, "501", name, body)
			expectReservation(t, retry, retryStatus, "")
			if committed {
				assertEqual(t, "重试返回原始订单", string(first.body), string(retry.body))
			} else {
				assertReservationTables(t, db, 2, 2, 2)
			}
		})
	}
}

func verifyOrderCommitBudget(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	raw := cfg.Clone()
	raw.ParseTime, raw.Loc = true, time.UTC
	real, err := mysqldriver.NewConnector(raw)
	requireOK(t, err)
	serverCommitted, releaseAck := make(chan struct{}), make(chan struct{})
	connector := &lostAckConnector{Connector: real, committed: true, committedSignal: serverCommitted, releaseAck: releaseAck}
	pool := sql.OpenDB(connector)
	t.Cleanup(func() { requireOK(t, pool.Close()) })
	faultDB, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: pool}), &gorm.Config{})
	requireOK(t, err)
	budget := admission.Partition(4, 1)
	server, orders := protectedTrafficServer(t, faultDB, budget, nil)
	base := server.URL
	release := sync.OnceFunc(func() { close(releaseAck) })
	defer release()

	start := time.Now()
	pending := asyncReservation(t, base, "501", "late-commit", reservationOne)
	select {
	case <-serverCommitted:
	case <-time.After(4 * time.Second):
		t.Fatal("未在预算内确认 MySQL 已提交")
	}
	expectReservation(t, awaitReservation(t, pending), 503, "ORDER_RESULT_UNKNOWN")
	elapsed := time.Since(start)
	if elapsed < 5*time.Second || elapsed > 6*time.Second {
		t.Fatalf("提交回执丢失后应在 5 秒预算结束时响应，实际 %v", elapsed)
	}
	t.Logf("MySQL 已提交但回执仍阻塞，HTTP 在 %v 后返回 503 ORDER_RESULT_UNKNOWN", elapsed)
	assertEqual(t, "未重跑已提交事务", int32(1), connector.attempts.Load())
	assertEqual(t, "已响应未知但连接未归还时仍持有准入", 1, budget.Create.Stats().InUse)
	expectReservation(t, submitReservation(t.Context(), base, "501", "late-commit", reservationOne), 503, "DATABASE_OVERLOADED")
	release()
	orders.WaitForTransactions()
	expectReservation(t, submitReservation(t.Context(), base, "501", "late-commit", reservationOne), 200, "")
	assertReservationTables(t, db, 1, 1, 1)
}

// 只在驱动提交边界注入故障。SQL 和事务结果均由真实 MySQL 产生。
type lostAckConnector struct {
	driver.Connector
	committed       bool
	attempts        atomic.Int32
	connections     atomic.Int32
	committedSignal chan<- struct{}
	releaseAck      <-chan struct{}
	beforeCommit    chan<- struct{}
	allowCommit     <-chan struct{}
}

func (c *lostAckConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.connections.Add(1)
	return &lostAckConn{Conn: conn, owner: c}, nil
}

type lostAckConn struct {
	driver.Conn
	owner  *lostAckConnector
	closed bool
}

func (c *lostAckConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	if options.Isolation != driver.IsolationLevel(sql.LevelReadCommitted) {
		_ = tx.Rollback()
		return nil, io.ErrUnexpectedEOF
	}
	return &lostAckTx{Tx: tx, conn: c}, nil
}

func (c *lostAckConn) IsValid() bool {
	return !c.closed && c.Conn.(driver.Validator).IsValid()
}

type lostAckTx struct {
	driver.Tx
	conn *lostAckConn
}

func (tx *lostAckTx) Commit() error {
	owner := tx.conn.owner
	if owner.attempts.Add(1) != 1 {
		return tx.Tx.Commit()
	}
	if owner.beforeCommit != nil {
		close(owner.beforeCommit)
		<-owner.allowCommit
		return tx.Tx.Commit()
	}
	var err error
	if owner.committed {
		err = tx.Tx.Commit()
	} else {
		err = tx.Tx.Rollback()
	}
	if err != nil {
		return err
	}
	if owner.committedSignal != nil {
		close(owner.committedSignal)
		<-owner.releaseAck
	}
	tx.conn.closed = true
	return io.ErrUnexpectedEOF
}
