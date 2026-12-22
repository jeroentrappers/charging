import { LineChart, Line, XAxis, YAxis, Tooltip, ResponsiveContainer } from 'recharts'

// The one chart the app draws. Load it lazily: recharts is by far the largest
// dependency after the map, and most visits never need it.
export default function PriceChart(props: {
  data: object[]
  x: string
  y: string
  height: number
  type?: 'monotone' | 'stepAfter'
  yWidth?: number
  autoDomain?: boolean
  allowDecimals?: boolean
  format?: (v: number) => string
}) {
  const { format } = props
  return (
    <ResponsiveContainer width="100%" height={props.height}>
      <LineChart data={props.data} margin={{ top: 8, right: 8, bottom: 0, left: -16 }}>
        <XAxis dataKey={props.x} fontSize={11} />
        <YAxis fontSize={11} width={props.yWidth} domain={props.autoDomain ? ['auto', 'auto'] : undefined} allowDecimals={props.allowDecimals} />
        <Tooltip formatter={format ? (v: number) => format(v) : undefined} />
        <Line type={props.type ?? 'monotone'} dataKey={props.y} stroke="#15803d" strokeWidth={2} dot={false} />
      </LineChart>
    </ResponsiveContainer>
  )
}
