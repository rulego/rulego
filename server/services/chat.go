package services

import "github.com/rulego/rulego/server/model"

// ChatLimiterKeyFunc 为聊天直通接口返回限流键（如使用 UserContext.Attrs 中的真实用户 ID）。
// 返回空串时回退到 UserContext.Username。
type ChatLimiterKeyFunc func(user *model.UserContext) string
