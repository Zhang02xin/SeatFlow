package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
)

func main() {
	initBase := flag.Bool("init-base", false, "先在空库中初始化 2.x 基础表")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		log.Fatal("要求 MYSQL_DSN")
	}
	db, err := repository.OpenMySQL(dsn)
	if err != nil {
		log.Fatal(err)
	}
	if *initBase {
		if err := repository.InitializeSchema(ctx, db); err != nil {
			log.Fatal(err)
		}
	}
	if err := repository.MigrateNotifications(ctx, db); err != nil {
		log.Fatal(err)
	}
	log.Print("3.3 订单通知结构已就绪")
}
