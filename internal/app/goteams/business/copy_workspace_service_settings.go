package business

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"goteams/internal/app/goteams/define"

	"github.com/lib/pq"
	"github.com/spf13/cast"
	"github.com/zhimaAi/go_tools/msql"
)

func (c *TemplateConfigCopier) issueSettingsRow(source string) (msql.Params, error) {
	if !c.issueWorkspace {
		return nil, nil
	}
	rows, err := c.sourceRows(source)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("template source %s has %d workspace settings rows", source, len(rows))
	}
	if rows[0] == nil {
		return nil, fmt.Errorf("template source %s has an empty settings row", source)
	}
	return rows[0], nil
}

// mapTemplateIDs 保留顺序，并拒绝丢失引用，以免空列表改变规则的适用范围。
func mapTemplateIDs(ids []int, mapping map[int]int, kind string, allowZero bool) ([]int, error) {
	result := make([]int, len(ids))
	for i, id := range ids {
		if id == 0 && allowZero {
			continue
		}
		mapped := mapping[id]
		if mapped <= 0 {
			return nil, fmt.Errorf("template %s id %d has no destination", kind, id)
		}
		result[i] = mapped
	}
	return result, nil
}

func (c *TemplateConfigCopier) copyStatusActions() error {
	if !c.issueWorkspace {
		return nil
	}
	settings, err := c.issueSettingsRow(SrcWorkspacesSettings)
	if err != nil {
		return err
	}
	actions, err := c.sourceRows(SrcWorkspaceStatusActions)
	if err != nil {
		return err
	}
	mappings, err := c.sourceRows(SrcWorkspaceStatusActionMappings)
	if err != nil {
		return err
	}
	actionIDs := make(map[int]int, len(actions))
	for _, action := range actions {
		oldID := cast.ToInt(action["id"])
		if oldID <= 0 || actionIDs[oldID] != 0 {
			return ErrStatusActionInvalid
		}
		rows, err := statusActionRows(c.tx, `INSERT INTO `+define.TableWorkspaceStatusActions+`
			(admin_id, workspace_id, type_key, name, created_at, updated_at)
			VALUES ($1,$2,'requirement',$3,$4,$4) RETURNING id`, c.adminId, c.newWsId, action["name"], c.now)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return ErrStatusActionInvalid
		}
		newID, err := strconv.Atoi(rows[0]["id"])
		if err != nil || newID <= 0 {
			return ErrStatusActionInvalid
		}
		actionIDs[oldID] = newID
	}
	for _, row := range mappings {
		change := WorkspaceStatusActionChangeModel{
			AdminId: c.adminId, WorkspaceId: c.newWsId,
			Mapping: &WorkspaceStatusActionMappingModel{
				SourceStatusId: c.mappings.statuses[cast.ToInt(row["source_status_id"])],
				ActionId:       actionIDs[cast.ToInt(row["action_id"])],
				TargetStatusId: c.mappings.statuses[cast.ToInt(row["target_status_id"])],
			},
		}
		if err := writeStatusActionMapping(c.tx, change, c.now); err != nil {
			return err
		}
	}
	if raw, ok := settings["requirement_status_action_enabled"]; ok {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return err
		}
		_, err = statusActionExec(c.tx, `UPDATE `+define.TableWorkspaceSettings+`
			SET requirement_status_action_enabled=$3, updated_at=$4 WHERE admin_id=$1 AND workspace_id=$2`,
			c.adminId, c.newWsId, enabled, c.now)
		return err
	}
	return nil
}

// prepareTemplateSLA 保留仍可配置的阶段和策略，清除绑定源部署的 Webhook。
func prepareTemplateSLA(row msql.Params) error {
	for _, key := range []string{"stages", "policies"} {
		var definitions []slaStoredDefinition
		if err := json.Unmarshal([]byte(row[key]), &definitions); err != nil {
			return fmt.Errorf("decode SLA %s: %w", key, err)
		}
		active := make([]slaStoredDefinition, 0, len(definitions))
		for _, item := range definitions {
			if item.ArchivedAt != 0 {
				continue
			}
			if key == "policies" {
				var config slaPolicyConfig
				if err := json.Unmarshal(item.Config, &config); err != nil {
					return fmt.Errorf("decode SLA policy %d: %w", item.Id, err)
				}
				config.Actions = slices.DeleteFunc(config.Actions, func(action slaAction) bool {
					return action.Channel == "webhook"
				})
				for i := range config.Actions {
					config.Actions[i].Webhooks = nil
				}
				config.Calendar.Timezone = ""
				config.Calendar.HolidayYears = nil
				var err error
				item.Config, err = json.Marshal(config)
				if err != nil {
					return err
				}
			}
			active = append(active, item)
		}
		data, err := json.Marshal(active)
		if err != nil {
			return err
		}
		row[key] = string(data)
	}
	return nil
}

func (c *TemplateConfigCopier) copySLASettings() error {
	row, err := c.issueSettingsRow(SrcSLASettings)
	if err != nil || row == nil {
		return err
	}
	enabled, err := strconv.ParseBool(row["enabled"])
	if err != nil {
		return err
	}
	nextID, err := strconv.ParseInt(row["next_definition_id"], 10, 64)
	if err != nil || nextID < 1 {
		return ErrSLAInvalid
	}
	// 读取端同样清理 Webhook，防止手工制作的包向目标工作空间带入外发动作。
	if err := prepareTemplateSLA(row); err != nil {
		return err
	}
	roleIDs, err := c.templateRolesIncludingAdmin()
	if err != nil {
		return err
	}
	if err := remapTemplateSLA(row, c.mappings, roleIDs, nextID); err != nil {
		return err
	}
	// 新工单空间默认已激活 SLA。复制关闭状态时，也保留这一事实，避免退回旧时效机制。
	return slaExec(c.tx, `INSERT INTO `+define.TableSLASettings+`
		(admin_id,workspace_id,enabled,timezone,activated_at,next_definition_id,stages,policies,created_at,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$5,$5)
		ON CONFLICT(admin_id,workspace_id) DO UPDATE SET enabled=EXCLUDED.enabled, timezone=EXCLUDED.timezone,
		activated_at=EXCLUDED.activated_at, next_definition_id=EXCLUDED.next_definition_id,
		stages=EXCLUDED.stages, policies=EXCLUDED.policies, pauses='[]', config_revision=0, clock_revision=0,
		updated_at=EXCLUDED.updated_at`, c.adminId, c.newWsId, enabled, row["timezone"], c.now, nextID, row["stages"], row["policies"])
}

func remapTemplateSLA(row msql.Params, mappings templateIDMappings, roleIDs map[int]int, nextID int64) error {
	stageIDs := map[int]bool{}
	definitionIDs := map[int]bool{}
	for _, key := range []string{"stages", "policies"} {
		var items []slaStoredDefinition
		if err := json.Unmarshal([]byte(row[key]), &items); err != nil {
			return err
		}
		for i := range items {
			item := &items[i]
			if item.Id <= 0 || int64(item.Id) >= nextID || definitionIDs[item.Id] {
				return fmt.Errorf("SLA %s contains invalid definition id %d", key, item.Id)
			}
			definitionIDs[item.Id] = true
			item.Revision = 1
			var err error
			if key == "stages" {
				item.Config, err = remapTemplateSLAStage(item.Config, mappings.statuses)
				stageIDs[item.Id] = true
			} else {
				err = remapTemplateSLAPolicy(item, mappings, roleIDs, stageIDs)
			}
			if err != nil {
				return fmt.Errorf("SLA %s definition %d: %w", key, item.Id, err)
			}
		}
		data, err := json.Marshal(items)
		if err != nil {
			return err
		}
		row[key] = string(data)
	}
	return nil
}

func remapTemplateSLAStage(raw json.RawMessage, statuses map[int]int) (json.RawMessage, error) {
	var config slaStageConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	for _, selector := range []*slaSelector{&config.From, &config.To} {
		ids, err := mapTemplateIDs(selector.StatusIds, statuses, "SLA status", false)
		if err != nil {
			return nil, err
		}
		selector.StatusIds = ids
	}
	if err := validateSLAStage(config); err != nil {
		return nil, err
	}
	return json.Marshal(config)
}

func remapTemplateSLAPolicy(item *slaStoredDefinition, mappings templateIDMappings, roleIDs map[int]int, stageIDs map[int]bool) error {
	var config slaPolicyConfig
	if err := json.Unmarshal(item.Config, &config); err != nil {
		return err
	}
	var err error
	if item.PriorityIds, err = mapTemplateIDs(item.PriorityIds, mappings.priorities, "SLA priority", true); err != nil {
		return err
	}
	if item.CategoryIds, err = mapTemplateIDs(item.CategoryIds, mappings.categories, "SLA category", true); err != nil {
		return err
	}
	for i := range config.Targets {
		target := &config.Targets[i]
		if !stageIDs[target.StageId] {
			return fmt.Errorf("SLA stage %d was not copied", target.StageId)
		}
		if target.PriorityId != 0 {
			mapped := mappings.priorities[target.PriorityId]
			if mapped <= 0 {
				return fmt.Errorf("SLA target priority %d was not copied", target.PriorityId)
			}
			target.PriorityId = mapped
		}
	}
	for i := range config.Actions {
		for j := range config.Actions[i].Recipients {
			recipient := &config.Actions[i].Recipients[j]
			if recipient.Type == "workspace_role" {
				mapped := roleIDs[recipient.RoleId]
				if mapped <= 0 {
					return fmt.Errorf("SLA recipient role %d was not copied", recipient.RoleId)
				}
				recipient.RoleId = mapped
			}
		}
	}
	if err := validateSLAPolicy(config); err != nil {
		return err
	}
	item.Config, err = json.Marshal(config)
	return err
}

func parseTemplateSatisfactionIDs(row msql.Params, field string) ([]int, error) {
	raw := row[field]
	if !strings.HasPrefix(raw, "{") || !strings.HasSuffix(raw, "}") {
		return nil, fmt.Errorf("template satisfaction %s is not a PostgreSQL array", field)
	}
	return parsePgIntArray(raw)
}

func (c *TemplateConfigCopier) copySatisfactionConfig() error {
	row, err := c.issueSettingsRow(SrcSatisfactionConfigs)
	if err != nil || row == nil {
		return err
	}
	statusIDs, err := parseTemplateSatisfactionIDs(row, "auto_status_ids")
	if err != nil {
		return err
	}
	statusIDs, err = mapTemplateIDs(statusIDs, c.mappings.statuses, "satisfaction status", false)
	if err != nil {
		return err
	}
	templateIDs, err := parseTemplateSatisfactionIDs(row, "auto_template_ids")
	if err != nil {
		return err
	}
	templateIDs, err = mapTemplateIDs(templateIDs, c.mappings.issueTemplates, "satisfaction invitation template", false)
	if err != nil {
		return err
	}
	_, err = satisfactionExec(c.tx, `INSERT INTO `+define.TableSatisfactionConfigs+`
		(admin_id,workspace_id,enabled,manual_enabled,validity_seconds,auto_creator_kinds,auto_status_ids,auto_template_ids,
		 rating_mode,rating_options,resolved_enabled,resolved_required,invitation_text,completion_text,updated_by,created_at,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$16)`,
		c.adminId, c.newWsId, row["enabled"], row["manual_enabled"], row["validity_seconds"], row["auto_creator_kinds"],
		pq.Array(statusIDs), pq.Array(templateIDs), row["rating_mode"], row["rating_options"], row["resolved_enabled"],
		row["resolved_required"], row["invitation_text"], row["completion_text"], c.userId, c.now)
	return err
}
