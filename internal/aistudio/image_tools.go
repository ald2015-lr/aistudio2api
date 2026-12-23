package aistudio

import (
	"fmt"
	"slices"
	"strings"
)

// 图片模型不带接不了的工具（见 docs/protocol.md 的“函数与 Google 工具”一节）：new-api、Cherry Studio 等客户端与中转给每个请求自动附带的
// 函数（save_memory 等）、联网搜索、代码执行，原先在 validateRequestedTools 按这次选中账户的目录行校验，图片模型的目录没有列出对应能力时
// 本地返回 400 参数错误（对外为通用的 “Request contains an invalid argument.”），请求不发上游。现在发送前按同一份目录行逐项去掉图片模型接不了
// 的工具，tool_choice 随之整理，prepareToolRequest 为它们写进系统指令的要求与核对契约一并撤回后按剩下的工具重新整理，请求照常出图，请求日志
// 记一行说明；目录列出的工具（如 -online 的联网搜索）照常发送。文本、Omni、视频、语音等模型不在范围，目录缺能力时照旧返回 400。
// 目录行没有函数声明能力（码 10）时，对话历史里的函数调用、函数结果与代码执行另改为文本发送（与 Omni 同一写法，见 prepareImageTools）。
// NB3 的放大（upscale）与分层 SVG（svg_layering）任务真的发送时整组工具不发，不看目录（官方说明这两种任务不带工具）

// imageToolModel 判断目录行是图片生成模型：能力码 21（image_route），没有视频码 20，也不是 Interaction 模型（图片模型的 field 79 不生效，
// 不会带 interactions_api，这里只是保险）。与 image_scope.go、models.go 的“图片模型”口径相同，覆盖 NB3 与旧图片模型
func imageToolModel(model Model) bool {
	caps := model.Capabilities
	return caps["image_route"] && !caps["video_route"] && !caps["interactions_api"]
}

// imageGoogleToolCapability 返回 Google 内置工具在模型目录里对应的能力名与能力码（与 validateRequestedTools 的对应关系相同）；
// 不认识的工具返回空串，留给 validateRequestedTools 照旧报错
func imageGoogleToolCapability(tool string) (string, int) {
	switch tool {
	case "code_execution":
		return "code_execution", 9
	case "google_search":
		return "google_search", 12
	case "url_context":
		return "browse", 13
	case "image_search":
		return "image_search", 54
	case "google_maps":
		return "google_maps", 58
	}
	return "", 0
}

// imageToolsDrop 为 dropImageTools 去掉的内容：dropped 为去掉的工具清单（按说明的写法，同一工具只列一次），choice 为一并忽略的
// tool_choice（没有时为空串），kept 为照常发送的工具清单
type imageToolsDrop struct {
	dropped []string
	choice  string
	kept    []string
}

// dropImageTools 按模型目录行逐项去掉图片模型接不了的工具，与 validateRequestedTools 的检查一一对应：函数声明（码 10）整组去掉；
// GoogleSearch 的网页搜索（码 12，两项都没写时默认网页）与图片搜索（码 54）分别去掉；Google 内置工具（码 9、12、13、54、58）逐个去掉。
// all 为真时（NB3 图片任务真的发送，见 prepareImageTools）不看目录，这些工具一律去掉，清单不带能力码。
// 地图与代码执行、url_context 同时使用、不认识的工具名与目录无关，不处理：前者由 prepareImageTools 在去掉之前按客户端原来的工具检查（见
// imageToolsConflict），后者照旧由 validateRequestedTools 返回 400（all 时地图等已经去掉，只剩不认识的工具名）。tool_choice 为 none 时
// 本来就不发工具，原样返回。
//
// 去掉了函数，或去掉后什么都不剩时，ToolConfig 整个清空（按 auto 处理）：客户端的 required、指定函数针对它附带的函数，不转嫁给剩下的搜索；
// 函数保留（目录有码 10）、只去掉部分 Google 工具时 ToolConfig 不动。去掉了任何工具时置 Dropped（自动打开内置工具照旧按“客户端声明过
// 工具”静默）。只改返回的副本：切片新建、指针复制，调用方的 tools 不变（换号时下一个账户看到的仍是客户端原来的工具）
func dropImageTools(tools Tools, model Model, all bool) (Tools, imageToolsDrop) {
	var drop imageToolsDrop
	if tools.ToolConfig.Mode == "none" {
		return tools, drop
	}
	caps := model.Capabilities
	has := func(capability string) bool { return !all && caps[capability] }
	addDropped := func(name string, code int) {
		label := name
		if !all {
			label = fmt.Sprintf("%s（能力码 %d）", name, code)
		}
		if !slices.Contains(drop.dropped, label) {
			// OpenAI Chat 的 web_search_options、Responses 的 web_search 同时写 GoogleSearch 与 Google 里的 google_search，只列一次
			drop.dropped = append(drop.dropped, label)
		}
	}
	kept := tools
	functionsDropped := false
	if len(tools.Functions) > 0 && !has("function_declarations") {
		addDropped(fmt.Sprintf("%d 个函数声明", len(tools.Functions)), 10)
		kept.Functions, functionsDropped = nil, true
	}
	if search := tools.GoogleSearch; search != nil {
		needWeb, needImage := search.WebSearch || !search.ImageSearch, search.ImageSearch
		keepWeb, keepImage := needWeb && has("google_search"), needImage && has("image_search")
		if needWeb && !keepWeb {
			addDropped("google_search", 12)
		}
		if needImage && !keepImage {
			addDropped("image_search", 54)
		}
		switch {
		case !keepWeb && !keepImage:
			kept.GoogleSearch = nil
		case needWeb != keepWeb || needImage != keepImage:
			copied := *search
			copied.WebSearch, copied.ImageSearch = keepWeb, keepImage
			kept.GoogleSearch = &copied
		}
	}
	if len(tools.Google) > 0 {
		kept.Google = nil
		for _, tool := range tools.Google {
			if capability, code := imageGoogleToolCapability(tool); capability != "" && !has(capability) {
				addDropped(tool, code)
				continue
			}
			kept.Google = append(kept.Google, tool)
		}
	}
	if len(drop.dropped) == 0 {
		return tools, imageToolsDrop{}
	}
	nothingLeft := len(kept.Functions) == 0 && len(kept.Google) == 0 && kept.GoogleSearch == nil
	if functionsDropped || nothingLeft {
		switch config := tools.ToolConfig; {
		case len(config.AllowedFunctionNames) > 0:
			drop.choice = "tool_choice 指定的函数 " + strings.Join(config.AllowedFunctionNames, "、")
		case config.Mode == "required" || config.Mode == "validated":
			drop.choice = "tool_choice " + config.Mode
		}
		kept.ToolConfig = ToolConfig{}
	}
	kept.Dropped = true
	if len(kept.Functions) > 0 {
		drop.kept = append(drop.kept, fmt.Sprintf("%d 个函数声明", len(kept.Functions)))
	}
	if search := kept.GoogleSearch; search != nil {
		if search.WebSearch || !search.ImageSearch {
			drop.kept = append(drop.kept, "google_search")
		}
		if search.ImageSearch {
			drop.kept = append(drop.kept, "image_search")
		}
	}
	for _, tool := range kept.Google {
		if !slices.Contains(drop.kept, tool) {
			drop.kept = append(drop.kept, tool)
		}
	}
	return kept, drop
}

// imageToolsConflict 检查与目录无关的写法冲突：Google Maps 与 Code Execution、URL Context 同时使用，检查与错误文字都与
// validateRequestedTools 相同（tool_choice 为 none 时不发工具，同样不算）。prepareImageTools 在去掉工具之前按客户端原来的工具调用：
// 先去掉再交给 validateRequestedTools 时，目录没列出其中一边就看不到冲突，同一请求按所选账户的目录行时而本地 400、时而照常发送
func imageToolsConflict(tools Tools) error {
	if tools.ToolConfig.Mode == "none" || !slices.Contains(tools.Google, "google_maps") {
		return nil
	}
	if slices.Contains(tools.Google, "code_execution") || slices.Contains(tools.Google, "url_context") {
		return fmt.Errorf("google_maps 不能与 code_execution 或 url_context 同时使用")
	}
	return nil
}

// imageToolsNote 为给图片模型去掉了工具时写进请求日志的说明（WARN，来源为所选账户，换号时各记各的）：task 为空时是按所选账户的目录行
// 去掉的；task 为真的发送的 NB3 图片任务（upscale、svg_layering）时是任务整组不带工具，清单不带能力码，也不会有照常发送的工具
func imageToolsNote(modelID, task string, drop imageToolsDrop) string {
	note := fmt.Sprintf("模型目录没有给图片模型 %s 列出这些工具，已忽略、不发给上游：%s", modelID, strings.Join(drop.dropped, "、"))
	if task != "" {
		note = fmt.Sprintf("图片任务 %s 不带工具（与官方说明一致），已忽略、不发给上游：%s", task, strings.Join(drop.dropped, "、"))
	}
	if drop.choice != "" {
		note += "；" + drop.choice + " 一并忽略"
	}
	if len(drop.kept) > 0 {
		note += "；照常发送：" + strings.Join(drop.kept, "、")
	}
	return note
}

// imageToolHistoryNote 为图片模型的目录行没有函数声明能力（码 10）、对话历史里的工具痕迹已改为文本时写进请求日志的说明（WARN，来源为该账户，
// 换号时各记各的）
func imageToolHistoryNote(modelID string, count int) string {
	return fmt.Sprintf("模型目录没有给图片模型 %s 列出函数声明能力（能力码 10）：对话历史里的 %d 个函数调用、函数结果与代码执行已改为文本发送", modelID, count)
}

// prepareImageTools 在 Client.Generate 取到这次尝试的目录行之后、validateRequestedTools 之前调用，模型是图片模型时按这份目录行整理请求，
// 返回要写进请求日志的说明（去掉工具的一行在前，历史改为文本的一行在后）；其他模型原样返回、没有说明。build 为这次尝试走 Build 通道。
//
// 工具：按 dropImageTools 去掉目录没列出的工具。去掉了工具时先撤回 prepareToolRequest 的结果（系统指令恢复为客户端原文，清掉工具要求
// 与核对契约），换上剩下的工具再整理一次：剩下的工具照常写要求、建契约（例如保留的搜索的搜索偏好），什么都不剩时为空操作。重新整理
// 按构造不会失败（剩下的工具选择已经整理过，函数重名在选号前已报 400）；万一失败，按参数错误返回，不静默继续。
// 地图与代码执行、url_context 同时使用的写法冲突在去掉之前按客户端原来的工具检查（imageToolsConflict），按参数错误返回、不写说明，
// 不随所选账户的目录行、通道与是否发送图片任务变。
//
// 图片任务：NB3 的放大（upscale）与分层 SVG（svg_layering）任务真的发送时（Playground 通道、所选账户的目录行属于 NB3 范围，与
// prepareImageConfigForAccount 保留任务、encodeImageV3Config 发送任务的条件相同），整组工具不发，不看目录（官方说明这两种任务不带工具），
// 写的说明换成任务的一行，不再写按目录去掉的一行；撤回与重新整理同上，tool_choice 按“什么都不剩”整理。Build 通道与不在 NB3 范围的账户
// 不发任务，工具照常按目录处理。
//
// 历史：目录行没有码 10 时，对话历史里的函数调用、函数结果与代码执行按 InteractionToolHistoryAsText 改为文本（与 Omni 同一写法：
// “Tool call <名称>: <参数 JSON>”“Tool result <名称>: <结果 JSON>” 等，tool 消息改为用户消息）。同一段对话先用文本模型调用过 save_memory
// 等函数、再切到图片模型时历史里就有这些 part，原先原样发给没有函数能力的图片模型。与请求带不带工具、tool_choice 是否为 none 无关；
// 不按码 9 细分（目录有码 9 而没有码 10 的图片模型现实里没有）。没有要改写的 part 时请求原样不动。
//
// request 为这次尝试的副本（Client.Generate 按值接收）：工具的切片与指针都新建或复制，对话改写为新切片，不影响换号后的下一个账户
func prepareImageTools(request *GenerateRequest, entry modelEntry, build bool) ([]string, error) {
	model := entry.model
	if !imageToolModel(model) {
		return nil, nil
	}
	if err := imageToolsConflict(request.Tools); err != nil {
		return nil, err
	}
	task := ""
	if config := request.Config.ImageConfig; config != nil && !build && entry.defaults.ImageV3 {
		if _, ok := imageTasks[config.Task]; ok {
			task = config.Task
		}
	}
	var notes []string
	if tools, drop := dropImageTools(request.Tools, model, task != ""); len(drop.dropped) > 0 {
		if request.toolHints != "" {
			request.System = request.clientSystem
		}
		request.clientSystem, request.toolHints, request.toolContract = "", "", nil
		request.Tools = tools
		prepared, _, err := prepareToolRequest(*request)
		if err != nil {
			return nil, err
		}
		*request = prepared
		notes = append(notes, imageToolsNote(model.ID, task, drop))
	}
	if !model.Capabilities["function_declarations"] {
		// 只有真的改写了 part 才换上新对话：没有函数调用、结果与代码执行 part 时，tool 消息不单独改角色、不合并，请求字节不变
		if contents, converted := InteractionToolHistoryAsText(request.Contents); converted > 0 {
			request.Contents = contents
			notes = append(notes, imageToolHistoryNote(model.ID, converted))
		}
	}
	return notes, nil
}
