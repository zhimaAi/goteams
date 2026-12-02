export function notificationTarget(eventType) {
  switch (eventType) {
    case "issue_invite_commented":
      return { detailTab: "desc", feedbackTab: "public" };
    case "satisfaction_submitted":
      return { detailTab: "desc", feedbackTab: "satisfaction" };
    case "issue_invite_urged":
      return { detailTab: "desc", feedbackTab: "urge" };
    case "work_item_sla":
      return { detailTab: "sla", feedbackTab: "" };
    case "sla_overdue":
    case "sla_warning":
      return { detailTab: "aging", feedbackTab: "" };
    default:
      return { detailTab: "desc", feedbackTab: "" };
  }
}

// Only notification navigation clears its target; other deep links keep their tabs.
export function withoutNotificationTarget(query) {
  if (query.notification !== "1") return query;
  const { notification, detailTab, feedbackTab, ...rest } = query;
  return rest;
}

export function normalizeDetailTab(tab) {
  return [
    "desc",
    "history",
    "aging",
    "sla",
    "chat",
    "children",
    "defects",
    "expense",
    "agent",
  ].includes(tab)
    ? tab
    : "desc";
}
