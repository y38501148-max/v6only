package v6core

import (
	"database/sql"
	"net"
	"time"
)

type reasonKey struct {
	at     int64
	reason string
}

func classify(c net.Conn, reason string) {
	switch v := c.(type) {
	case *countingConn:
		v.reason = reason
	case *countingPacketConn:
		v.reason = reason
	}
}

type Summary struct {
	Bytes
	Started int64            `json:"started_at"`
	Month   int64            `json:"month_v4"`
	Today   int64            `json:"today_v4"`
	Reasons map[string]int64 `json:"reasons"`
}

// Triggers keep summaries consistent even when an older binary writes the
// seconds table after a downgrade. Migrate existing data once, in one commit.
func initRollups(db *sql.DB) error {
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var n int
	if e = tx.QueryRow("SELECT count(*) FROM meta WHERE key='rollups_v1'").Scan(&n); e != nil || n != 0 {
		return e
	}
	_, e = tx.Exec(`
 CREATE TABLE totals(id INTEGER PRIMARY KEY,v4_up INTEGER,v4_down INTEGER,v6_up INTEGER,v6_down INTEGER);
 CREATE TABLE minutes(at INTEGER PRIMARY KEY,v4_up INTEGER,v4_down INTEGER,v6_up INTEGER,v6_down INTEGER);
 CREATE TABLE hours(at INTEGER PRIMARY KEY,v4_up INTEGER,v4_down INTEGER,v6_up INTEGER,v6_down INTEGER);
 CREATE TABLE v4_reason(at INTEGER,reason TEXT,bytes INTEGER,PRIMARY KEY(at,reason)) WITHOUT ROWID;
 INSERT INTO minutes SELECT at/60*60,sum(v4_up),sum(v4_down),sum(v6_up),sum(v6_down) FROM traffic GROUP BY at/60;
 INSERT INTO hours SELECT at/3600*3600,sum(v4_up),sum(v4_down),sum(v6_up),sum(v6_down) FROM minutes GROUP BY at/3600;
 INSERT INTO totals SELECT 1,coalesce(sum(v4_up),0),coalesce(sum(v4_down),0),coalesce(sum(v6_up),0),coalesce(sum(v6_down),0) FROM hours;
 INSERT INTO meta VALUES('rollups_v1',1);
 `)
	if e != nil {
		return e
	}
	for _, op := range []string{"INSERT", "UPDATE"} {
		delta := ""
		for _, col := range []string{"v4_up", "v4_down", "v6_up", "v6_down"} {
			delta += ",NEW." + col
			if op == "UPDATE" {
				delta += "-OLD." + col
			}
		}
		body := "CREATE TRIGGER traffic_" + op + " AFTER " + op + " ON traffic BEGIN "
		for _, table := range []struct{ name, at string }{{"totals", "1"}, {"minutes", "NEW.at/60*60"}, {"hours", "NEW.at/3600*3600"}} {
			body += "INSERT INTO " + table.name + " VALUES(" + table.at + delta + ") ON CONFLICT DO UPDATE SET v4_up=v4_up+excluded.v4_up,v4_down=v4_down+excluded.v4_down,v6_up=v6_up+excluded.v6_up,v6_down=v6_down+excluded.v6_down; "
		}
		if _, e = tx.Exec(body + "END"); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func rollupsReady(db *sql.DB) bool {
	var n int
	return db.QueryRow("SELECT value FROM meta WHERE key='rollups_v1'").Scan(&n) == nil && n == 1
}

func trafficRows(db *sql.DB, from, to, step int64) (*sql.Rows, error) {
	table, unit := "minutes", int64(60)
	if step >= 3600 {
		table, unit = "hours", 3600
	}
	lo, hi := (from+unit-1)/unit*unit, to/unit*unit
	query := "SELECT at / ?1 * ?1,SUM(v4_up),SUM(v4_down),SUM(v6_up),SUM(v6_down) FROM "
	if lo >= hi || !rollupsReady(db) {
		return db.Query(query+"traffic WHERE at>=?2 AND at<?3 GROUP BY 1 ORDER BY 1", step, from, to)
	}
	// Only the two incomplete buckets need second-level data.
	return db.Query(query+"(SELECT * FROM traffic WHERE at>=?2 AND at<?3 UNION ALL SELECT * FROM "+table+" WHERE at>=?3 AND at<?4 UNION ALL SELECT * FROM traffic WHERE at>=?4 AND at<?5) GROUP BY 1 ORDER BY 1", step, from, lo, hi, to)
}
func ReadSummary(path string, now time.Time) (Summary, error) {
	s := Summary{Reasons: map[string]int64{}}
	db, e := sql.Open(trafficDriver, trafficDSN(path, false))
	if e != nil {
		return s, e
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Unix()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	if !rollupsReady(db) {
		// Before first start after upgrade, the writer has not migrated the file.
		for _, start := range []int64{0, month, today} {
			r, e := ReadTrafficDB(db, start, now.Unix()+1)
			if e != nil {
				return s, e
			}
			switch start {
			case 0:
				s.Started = r.StartedAt
				s.Bytes = r.Bytes
			case month:
				s.Month = r.V4Up + r.V4Down
				s.Reasons["unknown"] = s.Month
			}
			if start == today {
				s.Today = r.V4Up + r.V4Down
			}
		}
		return s, nil
	}
	tx, e := db.Begin()
	if e != nil {
		return s, e
	}
	defer tx.Rollback()
	e = tx.QueryRow("SELECT value,v4_up,v4_down,v6_up,v6_down FROM meta,totals WHERE key='started_at' AND id=1").Scan(&s.Started, &s.V4Up, &s.V4Down, &s.V6Up, &s.V6Down)
	if e != nil {
		return s, e
	}
	// Local midnight can fall inside a UTC hour.
	for _, v := range []struct {
		start int64
		out   *int64
	}{{month, &s.Month}, {today, &s.Today}} {
		boundary := (v.start + 3599) / 3600 * 3600
		e = tx.QueryRow("SELECT coalesce(sum(v4_up+v4_down),0) FROM (SELECT v4_up,v4_down FROM minutes WHERE at>=?1 AND at<?2 UNION ALL SELECT v4_up,v4_down FROM hours WHERE at>=?2)", v.start, boundary).Scan(v.out)
		if e != nil {
			return s, e
		}
	}
	rows, e := tx.Query("SELECT reason,sum(bytes) FROM v4_reason WHERE at>=? GROUP BY reason", month)
	if e != nil {
		return s, e
	}
	defer rows.Close()
	remainder := s.Month
	for rows.Next() {
		var k string
		var n int64
		if e = rows.Scan(&k, &n); e != nil {
			return s, e
		}
		s.Reasons[k] = n
		remainder -= n
	}
	if remainder > 0 {
		s.Reasons["unknown"] += remainder
	}
	return s, rows.Err()
}
