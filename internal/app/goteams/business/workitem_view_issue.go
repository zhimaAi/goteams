package business

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/lib/pq"
	"github.com/zhimaAi/go_tools/msql"
	"goteams/internal/app/goteams/define"
	"goteams/internal/app/goteams/validate"
)

func validateIssueFilterFields(adminId int, wsId, typeKey string, node ViewFilterNode) error {
	if typeKey != define.TypeKeyRequirement {
		return errors.New("issue filters require requirement type")
	}
	if err := validate.ValidateIssueFilter(node); err != nil {
		return err
	}
	workspaceId, err := strconv.Atoi(wsId)
	if err != nil || workspaceId <= 0 {
		return ErrSLAInvalid
	}
	issue, err := IsIssueWorkspace(adminId, workspaceId)
	if err != nil {
		return err
	}
	if !issue {
		return ErrSLAWorkspace
	}
	if node.Field != define.ViewFilterFieldSLAStatus || len(node.Values) == 0 {
		return nil
	}
	settings, err := getSLASettingsTx(nil, adminId, workspaceId, false)
	if err != nil {
		return err
	}
	if !settings.Enabled {
		return ErrSLAInvalid
	}
	stageId, _, err := validate.ParseSLAFilterValue(node.Values[0])
	if err != nil || stageId == 0 {
		return err
	}
	stages, err := listSLADefinitionsTx(nil, adminId, workspaceId, true)
	if err != nil {
		return err
	}
	for _, stage := range stages {
		if stage.Id == stageId {
			return nil
		}
	}
	return ErrSLANotFound
}

func (b *viewFilterBuilder) buildIssueFilter(node ViewFilterNode) (string, error) {
	if err := validateIssueFilterFields(b.adminId, b.wsId, b.typeKey, node); err != nil {
		return "", err
	}
	if len(node.Values) == 0 {
		return "", nil
	}
	return b.issueFilterSQL(node)
}

func (b *viewFilterBuilder) issueFilterSQL(node ViewFilterNode) (string, error) {
	if err := validate.ValidateIssueFilter(node); err != nil {
		return "", err
	}
	if len(node.Values) == 0 {
		return "", nil
	}
	if node.Field == define.ViewFilterFieldUrgeStatus {
		condition := `EXISTS (SELECT 1 FROM ` + define.TableWorkspaceIssueRequirements + ` urged
			WHERE urged.admin_id=r.admin_id AND urged.workspace_id=r.workspace_id
			AND urged.requirement_id=r.id AND urged.last_urged_at>0)`
		if node.Values[0] == "not_urged" {
			return `NOT ` + condition, nil
		}
		return condition, nil
	}
	base := `SELECT 1 FROM ` + define.TableSLACycles + ` cycle
		WHERE cycle.admin_id=r.admin_id AND cycle.workspace_id=r.workspace_id AND cycle.requirement_id=r.id`
	if node.Values[0] == "entered" {
		return `EXISTS (` + base + `)`, nil
	}
	// 值已经通过信任边界校验，阶段参数仍由驱动绑定。
	stageId, result, err := validate.ParseSLAFilterValue(node.Values[0])
	if err != nil {
		return "", err
	}
	if result == "running_on_time" || result == "running_overdue" {
		ids, err := b.runningSLAFilterIds(stageId, result)
		if err != nil {
			return "", err
		}
		return `r.id = ANY(` + b.addArg(pq.Array(ids)) + `::bigint[])`, nil
	}
	stageParam := b.addArg(stageId)
	comparison := `>`
	if result == "completed_on_time" {
		comparison = `<=`
	}
	// 先取最近周期再判定完成，防止旧的完成结果覆盖正在运行或中断的新周期。
	return `EXISTS (` + base + ` AND cycle.stage_id=` + stageParam + `
		AND cycle.id=(SELECT latest.id FROM ` + define.TableSLACycles + ` latest
			WHERE latest.admin_id=r.admin_id AND latest.workspace_id=r.workspace_id
			AND latest.requirement_id=r.id AND latest.stage_id=` + stageParam + `
			ORDER BY (latest.state='running') DESC,latest.id DESC LIMIT 1)
		AND cycle.state='completed' AND cycle.calculation_state='ready'
		AND cycle.elapsed_seconds ` + comparison + ` cycle.limit_seconds)`, nil
}

func matchesRunningSLAFilter(stage SLAStageResultModel, result string) bool {
	if stage.State != "running" || stage.CalculationState != "ready" || stage.ElapsedSeconds == nil {
		return false
	}
	if result == "running_overdue" {
		return *stage.ElapsedSeconds > stage.LimitSeconds
	}
	return result == "running_on_time" && *stage.ElapsedSeconds <= stage.LimitSeconds
}

func (b *viewFilterBuilder) runningSLAFilterIds(stageId int, result string) ([]int64, error) {
	key := result + ":" + strconv.Itoa(stageId)
	if ids, ok := b.slaRunningIds[key]; ok {
		return ids, nil
	}
	workspaceId, err := strconv.Atoi(b.wsId)
	if err != nil || workspaceId <= 0 {
		return nil, ErrSLAInvalid
	}
	scope, scopeArgs, err := buildDataViewScopeCondition(b.adminId, b.wsId, b.userId, 5)
	if err != nil {
		return nil, err
	}
	db, err := msql.GetDB(define.Postgres)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 分批读取沿用同一只读快照，暂停区间和周期不能在扫描途中切换版本。
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := slaExec(tx, "SET LOCAL statement_timeout='10s'"); err != nil {
		return nil, err
	}
	pauses, err := loadSLAPausesTx(tx, b.adminId, workspaceId)
	if err != nil {
		return nil, err
	}
	if b.slaEvaluatedAt == 0 {
		b.slaEvaluatedAt = time.Now().Unix()
	}
	// 运行周期唯一索引保证每个阶段只有一条；运行优先的选周期规则因此不需再查历史。
	query := "SELECT requirement_id," + slaCycleColumns + " FROM " + define.TableSLACycles + " filter_cycle" +
		" WHERE admin_id=$1 AND workspace_id=$2 AND stage_id=$3 AND state='running' AND requirement_id>$4" +
		" AND EXISTS (SELECT 1 FROM " + define.TableRequirements + " r WHERE r.admin_id=$1 AND r.workspace_id=$2" +
		" AND r.id=filter_cycle.requirement_id AND r.type='requirement' AND r.deleted_at=0"
	if scope != "" {
		query += " AND (" + scope + ")"
	}
	query += ") ORDER BY requirement_id LIMIT 200"
	ids := make([]int64, 0)
	for cursor := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		args := append([]any{b.adminId, workspaceId, stageId, cursor}, scopeArgs...)
		rows, err := slaRows(tx, query, args...)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			cursor, err = slaNumber(row, "requirement_id")
			if err != nil {
				return nil, err
			}
			cycle, err := slaCycleFromRow(row)
			if err != nil {
				return nil, err
			}
			stage, err := slaCycleProjection(cycle, pauses, b.slaEvaluatedAt)
			if err != nil {
				return nil, err
			}
			if matchesRunningSLAFilter(stage, result) {
				ids = append(ids, cursor)
			}
		}
	}
	if b.slaRunningIds == nil {
		b.slaRunningIds = make(map[string][]int64)
	}
	b.slaRunningIds[key] = ids
	return ids, nil
}
