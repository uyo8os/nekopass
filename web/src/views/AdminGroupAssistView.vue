<script setup lang="ts">
import { ref } from 'vue'
import { api, type AssistPause } from '../api'
import PageShell from '../PageShell.vue'
import { usePage } from '../page'

type Member = {
 id:number; name:string; enabled:boolean; ingress_enabled:boolean; group_enabled:boolean; online:boolean
 phase:'observing'|'applying'|'recovering'; observed_seconds:number; window_bytes:number
 bytes_per_second:number; high_seconds:number; remaining_seconds:number; last_trigger:number|null
}
type Details = {name:string;assist_pause:AssistPause;members:Member[]}
const props=defineProps<{groupID:number}>()
const details=ref<Details>()
const {me,loading,error,refresh}=usePage(async()=>{
 details.value=await api<Details>(`admin/node-groups/${props.groupID}/assist`)
},{admin:true,interval:1000})
const phases={observing:'观察中',applying:'应用中',recovering:'恢复中'}
function triggerTime(seconds:number|null){
 if(!seconds)return '—'
 return new Date((seconds+8*3600)*1000).toISOString().slice(0,19).replace('T',' ')
}
function phase(row:Member){
 if(!row.group_enabled)return '节点组已停用'
 if(!row.ingress_enabled)return '未启用入口'
 if(!row.enabled)return '已停用'
 return phases[row.phase]
}
function policyText(p:AssistPause){
 const condition=p.mode==='traffic'?`流量 > ${p.traffic_gb} GB`:`带宽 ≥ ${p.bandwidth_mbps} Mbps 的时间占比 ≥ ${p.high_percent}%`
 return `${p.window_minutes} 分钟滑动窗口 · ${condition} · 暂停 ${p.pause_seconds} 秒`
}
</script>
<template>
 <PageShell :me="me" :loading="loading" :error="error" active="nodes" admin>
  <section class="surface">
   <div class="section-header assist-header">
    <strong>辅助暂停<span v-if="details"> · {{ details.name }}</span></strong>
    <div class="admin-actions"><el-button tag="a" href="/admin/node_groups">返回节点组</el-button><el-button @click="refresh">刷新</el-button></div>
   </div>
   <div v-if="details" class="section-body">
    <p class="management-intro">{{policyText(details.assist_pause)}}</p>
    <el-table :data="details.members" row-key="id" empty-text="该节点组暂无节点">
     <el-table-column prop="name" label="节点名称" min-width="148" />
     <el-table-column label="状态" width="90"><template #default="{row}">
      <el-tag :type="!row.enabled?'info':row.online?'success':'warning'">{{!row.enabled?'已停用':row.online?'在线':'离线'}}</el-tag>
     </template></el-table-column>
     <el-table-column label="功能状态" min-width="145"><template #default="{row}">
      <el-tag :type="row.phase==='applying'?'warning':row.phase==='recovering'?'success':'primary'">{{phase(row)}}</el-tag>
      <small v-if="row.remaining_seconds"> 剩余 {{row.remaining_seconds}} 秒</small>
     </template></el-table-column>
     <el-table-column prop="observed_seconds" label="观察时间（秒）" min-width="130"/>
     <el-table-column label="窗口流量（GB）" min-width="142"><template #default="{row}">
      <span :title="row.window_bytes+' 字节'">{{(row.window_bytes/1e9).toFixed(6)}}</span>
     </template></el-table-column>
     <el-table-column label="带宽（Mbps）" min-width="126"><template #default="{row}">{{(row.bytes_per_second/125000).toFixed(3)}}</template></el-table-column>
     <el-table-column label="高带宽时间占比" min-width="134"><template #default="{row}">{{details.assist_pause.mode==='bandwidth'?(row.high_seconds*100/(details.assist_pause.window_minutes*60)).toFixed(2)+'%':'—'}}</template></el-table-column>
     <el-table-column label="达标累计时间（秒）" min-width="160"><template #default="{row}">{{details.assist_pause.mode==='bandwidth'?row.high_seconds:'—'}}</template></el-table-column>
     <el-table-column label="上次触发" min-width="178"><template #default="{row}">{{triggerTime(row.last_trigger)}}</template></el-table-column>
    </el-table>
    <p class="field-tip">每秒刷新。时间为北京时间。流量统计本组业务上行和下行之和，不乘计费倍率。应用中显示触发时的窗口数据，离线节点显示最后一次上报的状态。</p>
   </div>
  </section>
 </PageShell>
</template>
<style scoped>
.assist-header{flex-wrap:wrap;overflow-wrap:anywhere}
</style>
