<script setup lang="ts">
import type { AssistPause } from './api'
defineProps<{policy:AssistPause}>()
</script>

<template>
 <el-form-item label="辅助暂停">
  <el-switch v-model="policy.enabled" aria-label="辅助暂停" />
 </el-form-item>
 <div v-if="policy.enabled" class="assist-fields">
  <el-form-item label="触发方式">
   <el-radio-group v-model="policy.mode">
    <el-radio value="bandwidth">高带宽时间占比</el-radio>
    <el-radio value="traffic">窗口流量超限</el-radio>
   </el-radio-group>
  </el-form-item>
  <div class="form-grid">
   <el-form-item label="滑动窗口（分钟）" required>
    <el-input-number v-model="policy.window_minutes" :min="1" :max="1440" :precision="0" />
    <span class="field-tip">范围 1–1440 分钟</span>
   </el-form-item>
   <el-form-item v-if="policy.mode==='bandwidth'" label="带宽阈值（Mbps）" required>
    <el-input-number v-model="policy.bandwidth_mbps" :min="0.001" :max="1000000" :precision="3" />
    <span class="field-tip">0.001–1000000，最多 3 位小数</span>
   </el-form-item>
   <el-form-item v-else label="流量阈值（GB）" required>
    <el-input-number v-model="policy.traffic_gb" :min="0.001" :max="1000000" :precision="3" />
    <span class="field-tip">0.001–1000000，最多 3 位小数</span>
   </el-form-item>
   <el-form-item v-if="policy.mode==='bandwidth'" label="高带宽时间占比（%）" required>
    <el-input-number v-model="policy.high_percent" :min="0.01" :max="100" :precision="2" />
    <span class="field-tip">0.01–100，最多 2 位小数</span>
   </el-form-item>
   <el-form-item label="触发后暂停（秒）" required>
    <el-input-number v-model="policy.pause_seconds" :min="1" :max="3600" :precision="0" />
    <span class="field-tip">范围 1–3600 秒</span>
   </el-form-item>
  </div>
  <p class="assist-tip" v-if="policy.mode==='bandwidth'">窗口内按秒累计带宽 ≥ 阈值的时间。累计时间除以整个窗口时长，达到设定比例即暂停。达标时间可以不连续，不必等满窗口。</p>
  <p class="assist-tip" v-else>最近窗口内业务流量严格超过阈值即暂停，无须等满窗口。恰好等于阈值时不触发。</p>
  <div class="field-tip">每个节点独立统计本组业务上行和下行之和，不乘计费倍率。1 GB = 10 亿字节。<br>仅暂停该节点在本组的入口监听并断开现有连接，保留节点进程和控制连接。<br>恢复后清空本轮窗口，保留历史流量和用户计费记录。</div>
 </div>
</template>

<style scoped>
.assist-fields{margin-bottom:20px;padding:16px;border:1px solid var(--el-border-color-light);border-radius:12px}
.assist-tip{margin:0 0 10px;padding:10px 12px;line-height:1.65;border-radius:8px;background:var(--el-color-primary-light-9);color:var(--el-text-color-regular);font-size:13px}
.assist-fields :deep(.el-radio-group){gap:0 16px}
.assist-fields :deep(.el-radio){margin-right:0}
@media(max-width:560px){.assist-fields .form-grid{grid-template-columns:1fr}}
</style>
