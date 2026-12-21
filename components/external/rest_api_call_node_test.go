/*
 * Copyright 2023 The RuleGo Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package external

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test"
	"github.com/rulego/rulego/test/assert"
)

const (
	// 代理测试开关
	ENABLE_PROXY_TEST = false
	// 代理配置
	PROXY_HOST        = "127.0.0.1"
	HTTP_PROXY_PORT   = 10809
	SOCKS5_PROXY_PORT = 10808
)

func TestRestApiCallNode(t *testing.T) {
	var targetNodeType = "restApiCall"
	headers := map[string]string{"Content-Type": "application/json"}
	t.Run("NewNode", func(t *testing.T) {
		test.NodeNew(t, targetNodeType, &RestApiCallNode{}, types.Configuration{
			"requestMethod":            "POST",
			"maxParallelRequestsCount": 2000,
			"readTimeoutMs":            2000,
			"insecureSkipVerify":       false,
			"headers":                  headers,
		}, Registry)
	})

	t.Run("InitNode", func(t *testing.T) {
		test.NodeInit(t, targetNodeType, types.Configuration{
			"requestMethod":            "GET",
			"maxParallelRequestsCount": 100,
			"readTimeoutMs":            0,
			"withoutRequestBody":       true,
			"headers":                  headers,
		}, types.Configuration{
			"requestMethod":            "GET",
			"maxParallelRequestsCount": 100,
			"readTimeoutMs":            0,
			"withoutRequestBody":       true,
			"headers":                  headers,
		}, Registry)
	})

	t.Run("DefaultConfig", func(t *testing.T) {
		test.NodeInit(t, targetNodeType, types.Configuration{
			"requestMethod":            "POST",
			"maxParallelRequestsCount": 200,
			"readTimeoutMs":            2000,
			"insecureSkipVerify":       true,
			"headers":                  headers,
		}, types.Configuration{
			"requestMethod":            "POST",
			"maxParallelRequestsCount": 200,
			"readTimeoutMs":            2000,
			"insecureSkipVerify":       true,
			"headers":                  headers,
		}, Registry)
	})

	t.Run("OnMsg", func(t *testing.T) {
		// 用本地服务替代外网站点：外网延迟不可控，固定等待窗口下结果数量断言随机失败
		testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"message":"success"}`))
		}))
		defer testServer.Close()

		node1, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": testServer.URL,
			"requestMethod":          "POST",
		}, Registry)
		assert.Nil(t, err)

		node2, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": testServer.URL + "/",
			"requestMethod":          "GET",
		}, Registry)
		assert.Nil(t, err)

		// 代理指向本机必拒绝端口（1）：确定性快速失败，不依赖外网与 DNS
		node3, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": testServer.URL + "/",
			"requestMethod":          "GET",
			"enableProxy":            true,
			"proxyScheme":            "http",
			"proxyHost":              "127.0.0.1",
			"proxyPort":              1,
		}, Registry)
		assert.Nil(t, err)

		node4, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": testServer.URL + "/",
			"requestMethod":          "GET",
			"withoutRequestBody":     true,
		}, Registry)
		assert.Nil(t, err)

		metaData := types.BuildMetadata(make(map[string]string))
		metaData.PutValue("productType", "test")
		msgList := []test.Msg{
			{
				MetaData:   metaData,
				MsgType:    "ACTIVITY_EVENT2",
				Data:       "{\"temperature\":60}",
				AfterSleep: time.Millisecond * 200,
			},
		}

		// 收集结果后在主测试协程断言，避免并发访问 t
		type result struct {
			node         string
			relationType string
			statusCode   string
			err          error
		}
		var mu sync.Mutex
		results := make([]result, 0, 4)
		collect := func(node string) func(msg types.RuleMsg, relationType string, err error) {
			return func(msg types.RuleMsg, relationType string, err error) {
				mu.Lock()
				results = append(results, result{
					node:         node,
					relationType: relationType,
					statusCode:   msg.Metadata.GetValue(StatusCodeMetadataKey),
					err:          err,
				})
				mu.Unlock()
			}
		}

		var nodeList = []test.NodeAndCallback{
			{Node: node1, MsgList: msgList, Callback: collect("node1")},
			{Node: node2, MsgList: msgList, Callback: collect("node2")},
			{Node: node3, MsgList: msgList, Callback: collect("node3")},
			{Node: node4, MsgList: msgList, Callback: collect("node4")},
		}
		for _, item := range nodeList {
			test.NodeOnMsgWithChildren(t, item.Node, item.MsgList, item.ChildrenNodes, item.Callback)
		}

		// 轮询等待回调到齐，上限 3 秒（覆盖 readTimeoutMs 默认 2000ms 的超时返回）
		deadline := time.Now().Add(time.Second * 3)
		for {
			mu.Lock()
			done := len(results) == 4
			mu.Unlock()
			if done || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Millisecond * 10)
		}

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 4, len(results))
		byNode := make(map[string]result, 4)
		for _, r := range results {
			byNode[r.node] = r
		}
		for _, name := range []string{"node1", "node2", "node4"} {
			r := byNode[name]
			assert.Equal(t, types.Success, r.relationType)
			assert.Equal(t, "200", r.statusCode)
		}
		assert.Equal(t, types.Failure, byNode["node3"].relationType)
	})

	//SSE(Server-Sent Events)流式请求
	t.Run("SSEOnMsg", func(t *testing.T) {
		sseServer := os.Getenv("TEST_SSE_SERVER")
		if sseServer == "" {
			return
		}
		node1, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"headers":                map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream"},
			"restEndpointUrlPattern": sseServer,
			"requestMethod":          "POST",
		}, Registry)
		assert.Nil(t, err)

		//404
		node2, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"headers":                map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream"},
			"restEndpointUrlPattern": sseServer + "/nothings/",
			"requestMethod":          "POST",
		}, Registry)
		assert.Nil(t, err)

		done := false

		metaData := types.BuildMetadata(make(map[string]string))
		metaData.PutValue("productType", "test")

		msgList := []test.Msg{
			{
				MetaData:   metaData,
				MsgType:    "chat",
				Data:       "{\"model\": \"chatglm3-6b-32k\", \"messages\": [{\"role\": \"system\", \"content\": \"You are ChatGLM3, a large language model trained by Zhipu.AI. Follow the user's instructions carefully. Respond using markdown.\"}, {\"role\": \"user\", \"content\": \"你好，给我讲一个故事，大概100字\"}], \"stream\": true, \"max_tokens\": 100, \"temperature\": 0.8, \"top_p\": 0.8}",
				AfterSleep: time.Millisecond * 200,
			},
		}
		var nodeList = []test.NodeAndCallback{
			{
				Node:    node1,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					assert.Equal(t, types.Success, relationType)
					assert.Equal(t, "200", msg.Metadata.GetValue(StatusCodeMetadataKey))
					if msg.GetData() == "[DONE]" {
						done = true
						assert.Equal(t, "data", msg.Metadata.GetValue(EventTypeMetadataKey))
					}
				},
			},
			{
				Node:    node2,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					assert.Equal(t, types.Failure, relationType)
					assert.Equal(t, "404", msg.Metadata.GetValue(StatusCodeMetadataKey))
				},
			},
		}
		for _, item := range nodeList {
			test.NodeOnMsgWithChildren(t, item.Node, item.MsgList, item.ChildrenNodes, item.Callback)
		}

		time.Sleep(time.Second * 1)
		assert.True(t, done)
	})

	// 代理测试
	t.Run("ProxyTest", func(t *testing.T) {
		// 检查是否启用代理测试
		if !ENABLE_PROXY_TEST {
			t.Skip("跳过代理测试，修改常量 ENABLE_PROXY_TEST 为 true 来启用")
			return
		}

		// 创建测试服务器
		testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"message":"success"}`))
		}))
		defer testServer.Close()

		// HTTP代理测试
		node1, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": "https://rulego.cc",
			"requestMethod":          "GET",
			"enableProxy":            true,
			"proxyScheme":            "http",
			"proxyHost":              PROXY_HOST,
			"proxyPort":              HTTP_PROXY_PORT,
		}, Registry)
		assert.Nil(t, err)
		defer node1.Destroy()

		// 带认证的HTTP代理测试
		node2, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": "https://rulego.cc",
			"requestMethod":          "GET",
			"enableProxy":            true,
			"proxyScheme":            "http",
			"proxyHost":              PROXY_HOST,
			"proxyPort":              HTTP_PROXY_PORT,
			"proxyUser":              "testuser",
			"proxyPassword":          "testpass",
		}, Registry)
		assert.Nil(t, err)
		defer node2.Destroy()

		// SOCKS5代理测试
		node3, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern": "https://rulego.cc",
			"requestMethod":          "GET",
			"enableProxy":            true,
			"proxyScheme":            "socks5",
			"proxyHost":              PROXY_HOST,
			"proxyPort":              SOCKS5_PROXY_PORT,
		}, Registry)
		assert.Nil(t, err)
		defer node3.Destroy()

		// 系统代理测试
		node4, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
			"restEndpointUrlPattern":   "https://rulego.cc",
			"requestMethod":            "GET",
			"enableProxy":              true,
			"useSystemProxyProperties": true,
		}, Registry)
		assert.Nil(t, err)
		defer node4.Destroy()

		metaData := types.BuildMetadata(make(map[string]string))
		msgList := []test.Msg{
			{
				MetaData:   metaData,
				MsgType:    "TEST",
				Data:       `{"test":"data"}`,
				AfterSleep: time.Millisecond * 100,
			},
		}

		// 注意：这些测试可能会失败，因为代理服务器可能不存在
		// 这里主要测试代理配置是否正确解析和应用
		var nodeList = []test.NodeAndCallback{
			{
				Node:    node1,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					assert.Equal(t, types.Success, relationType)
				},
			},
			{
				Node:    node2,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					assert.Equal(t, types.Success, relationType)
				},
			},
			{
				Node:    node3,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					assert.Equal(t, types.Success, relationType)
				},
			},
			{
				Node:    node4,
				MsgList: msgList,
				Callback: func(msg types.RuleMsg, relationType string, err error) {
					//assert.Equal(t, types.Success, relationType)
				},
			},
		}

		for _, item := range nodeList {
			test.NodeOnMsgWithChildren(t, item.Node, item.MsgList, item.ChildrenNodes, item.Callback)
		}
		time.Sleep(time.Second * 3)
	})

	// 代理配置验证测试
	t.Run("ProxyConfigurationValidation", func(t *testing.T) {
		// 测试有效的代理配置
		t.Run("ValidProxyConfig", func(t *testing.T) {
			node, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
				"restEndpointUrlPattern": "https://httpbin.org/get",
				"requestMethod":          "GET",
				"enableProxy":            true,
				"proxyScheme":            "http",
				"proxyHost":              "proxy.example.com",
				"proxyPort":              8080,
			}, Registry)
			assert.Nil(t, err)
			defer node.Destroy()
		})

		// 测试有效的SOCKS5代理配置
		t.Run("ValidSOCKS5ProxyConfig", func(t *testing.T) {
			node, err := test.CreateAndInitNode(targetNodeType, types.Configuration{
				"restEndpointUrlPattern": "https://httpbin.org/get",
				"requestMethod":          "GET",
				"enableProxy":            true,
				"proxyScheme":            "socks5",
				"proxyHost":              "127.0.0.1",
				"proxyPort":              1080,
				"proxyUser":              "user",
				"proxyPassword":          "pass",
			}, Registry)
			assert.Nil(t, err)
			defer node.Destroy()
		})
	})
}

// 钉死 readTimeoutMs 的实际解码行为（mitchellh/mapstructure v1.5.0 的 ZeroFields
// 不清 map 中缺失的键，New() 预置的 2000 得以保留；若日后更换解码器把缺键清零，
// http.Client{Timeout:0} 会让上游挂起时链路 goroutine 永久阻塞）。显式传 0（SSE 流）必须保留。
func TestRestApiCallNodeReadTimeoutDefault(t *testing.T) {
	config := types.NewConfig()

	node := (&RestApiCallNode{}).New()
	err := node.Init(config, types.Configuration{
		"restEndpointUrlPattern": "http://127.0.0.1:1/test",
	})
	assert.Nil(t, err)
	assert.Equal(t, 2000, node.(*RestApiCallNode).Config.ReadTimeoutMs)

	nodeExplicitZero := (&RestApiCallNode{}).New()
	err = nodeExplicitZero.Init(config, types.Configuration{
		"restEndpointUrlPattern": "http://127.0.0.1:1/test",
		"readTimeoutMs":          0,
	})
	assert.Nil(t, err)
	assert.Equal(t, 0, nodeExplicitZero.(*RestApiCallNode).Config.ReadTimeoutMs)
}

// 默认必须校验 HTTPS 证书（CWE-295）；自签场景显式 insecureSkipVerify=true 才跳过
func TestRestApiCallNodeTLSVerifyDefault(t *testing.T) {
	config := types.NewConfig()

	node := (&RestApiCallNode{}).New()
	err := node.Init(config, types.Configuration{
		"restEndpointUrlPattern": "https://127.0.0.1:1/test",
	})
	assert.Nil(t, err)
	restNode := node.(*RestApiCallNode)
	assert.Equal(t, false, restNode.Config.InsecureSkipVerify)
	transport := restNode.httpClient.Transport.(*http.Transport)
	assert.NotNil(t, transport.TLSClientConfig)
	assert.Equal(t, false, transport.TLSClientConfig.InsecureSkipVerify)

	skipNode := (&RestApiCallNode{}).New()
	err = skipNode.Init(config, types.Configuration{
		"restEndpointUrlPattern": "https://127.0.0.1:1/test",
		"insecureSkipVerify":     true,
	})
	assert.Nil(t, err)
	skipTransport := skipNode.(*RestApiCallNode).httpClient.Transport.(*http.Transport)
	assert.Equal(t, true, skipTransport.TLSClientConfig.InsecureSkipVerify)
}
